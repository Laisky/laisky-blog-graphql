package files

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"fmt"
	"strings"
	"time"

	errors "github.com/Laisky/errors/v2"
)

// summaryPublication is the decision + payload for one file summary generation,
// produced off the transaction path (no model call under a lock) and then published
// atomically with the corresponding chunk generation (§4.1, §4.2).
type summaryPublication struct {
	contentHash    string
	publish        bool // whether summary_* columns should be written
	text           string
	wordCount      int
	source         SummarySource
	status         SummaryStatus
	model          string
	promptVersion  string
	generationKey  string
	errorCode      string
	enqueueRefresh bool
	usedModelCall  bool
	latencyMS      int64
}

// buildSummaryPublication decides whether to reuse, generate, or fall back to a
// deterministic summary for the given content generation. It performs the model call
// (if any) here, outside any transaction. A ready model summary is returned when the
// output validates; otherwise a bounded deterministic fallback marked degraded is
// returned together with a request to enqueue a SUMMARY_REFRESH job (§4.4, §4.6).
func (s *Service) buildSummaryPublication(ctx context.Context, apiKey, content, fileContentHash string, existing *File) (pub summaryPublication) {
	startedAt := time.Now()
	defer func() {
		pub.latencyMS = time.Since(startedAt).Milliseconds()
	}()
	cfg := s.settings.Index.FileSummary
	maxWords, maxBytes := ClampSummaryLimits(cfg.MaxWords, cfg.MaxBytes)
	genKey := summaryGenerationKey(fileContentHash, cfg.Model, cfg.PromptVersion, maxWords, maxBytes)

	// Reuse a summary only when both the content generation and the effective
	// generation key match. This keeps content-preserving renames cheap while
	// forcing a refresh when the model, prompt, or limits change (§4.3, G5).
	if existing != nil &&
		existing.SummaryContentHash == fileContentHash &&
		existing.SummaryGenerationKey == genKey &&
		(existing.SummaryStatus == string(SummaryStatusReady) || existing.SummaryStatus == string(SummaryStatusDegraded)) {
		// A reused degraded summary still needs its refresh. A move leaves the
		// queued one behind at the old path; dedup keeps this to one per path.
		return summaryPublication{
			contentHash: fileContentHash, publish: false, generationKey: genKey,
			enqueueRefresh: existing.SummaryStatus == string(SummaryStatusDegraded),
		}
	}

	pub = summaryPublication{
		contentHash:   fileContentHash,
		publish:       true,
		promptVersion: cfg.PromptVersion,
		generationKey: genKey,
	}

	switch {
	case s.summarizer != nil && strings.TrimSpace(apiKey) != "":
		raw, err := s.summarizer.GenerateFileSummary(ctx, apiKey, content)
		pub.usedModelCall = true
		if err == nil {
			if text, wc, ok := NormalizeSummary(raw, maxWords, maxBytes); ok {
				pub.text = text
				pub.wordCount = wc
				pub.source = SummarySourceModel
				pub.status = SummaryStatusReady
				pub.model = cfg.Model
				return pub
			}
			pub.errorCode = "invalid_summary_output"
		} else {
			pub.errorCode = classifySummaryError(err)
		}
	case s.summarizer == nil:
		pub.errorCode = "summarizer_disabled"
	default:
		pub.errorCode = "credential_unavailable"
	}

	// Degraded deterministic fallback: always bounded and grounded, never rejected.
	pub.text = DeterministicFileSummaryFallback(content, maxWords, maxBytes)
	pub.wordCount = SummaryWordCount(pub.text)
	pub.source = SummarySourceDeterministicFallback
	pub.status = SummaryStatusDegraded
	pub.model = ""
	pub.enqueueRefresh = true
	return pub
}

// summaryGenerationKey is SHA-256 over the content hash, model, prompt version, and
// effective limits. A model, prompt, or limit change alters the key so a refresh can
// be scheduled even when the file bytes are unchanged (§5.1).
func summaryGenerationKey(contentHash, model, promptVersion string, maxWords, maxBytes int) string {
	h := sha256.New()
	_, _ = fmt.Fprintf(h, "%s\x00%s\x00%s\x00%d\x00%d", contentHash, model, promptVersion, maxWords, maxBytes)
	return hex.EncodeToString(h.Sum(nil))
}

// classifySummaryError maps a generation error to a safe machine code that never
// echoes source content or provider bodies (§7.2).
func classifySummaryError(err error) string {
	switch {
	case err == nil:
		return ""
	case errors.Is(err, errSummaryBudgetExhausted):
		return "budget_exhausted"
	case errors.Is(err, context.Canceled):
		return "canceled"
	case errors.Is(err, context.DeadlineExceeded):
		return "timeout"
	default:
		return "provider_error"
	}
}

// activeRAGFile carries the policy and identity needed before publication.
type activeRAGFile struct {
	contentHash          string
	summaryGenerationKey string
	version              string
	skipRAGIndex         bool
}

// checkActiveRAGFileTx reads the current generation, locking the row on Postgres.
func (s *Service) checkActiveRAGFileTx(ctx context.Context, tx *sql.Tx, job FileIndexJob) (activeRAGFile, error) {
	sel := `SELECT content_hash, summary_generation_key, incarnation_id || ':' || CAST(revision AS TEXT), skip_rag_index FROM mcp_files WHERE apikey_hash = ? AND project = ? AND path = ? AND system_owner = ? AND deleted = FALSE LIMIT 1`
	if s.isPostgres {
		sel += " FOR UPDATE"
	}
	var current activeRAGFile
	err := tx.QueryRowContext(ctx, rebindSQL(sel, s.isPostgres), job.APIKeyHash, job.Project, job.FilePath, "").Scan(&current.contentHash, &current.summaryGenerationKey, &current.version, &current.skipRAGIndex)
	return current, err
}

// publishSummaryTx writes the validated summary metadata onto the active user row.
// It is a no-op when the publication only reuses an existing summary.
func (s *Service) publishSummaryTx(ctx context.Context, tx *sql.Tx, job FileIndexJob, pub summaryPublication, now time.Time) error {
	if !pub.publish {
		return nil
	}
	_, err := tx.ExecContext(ctx,
		rebindSQL(`UPDATE mcp_files SET
			file_summary = ?, summary_content_hash = ?, summary_word_count = ?,
			summary_source = ?, summary_model = ?, summary_prompt_version = ?,
			summary_generation_key = ?, summary_status = ?, summary_updated_at = ?,
			summary_error_code = ?
		WHERE apikey_hash = ? AND project = ? AND path = ? AND system_owner = ? AND deleted = FALSE`, s.isPostgres),
		pub.text,
		pub.contentHash,
		pub.wordCount,
		string(pub.source),
		pub.model,
		pub.promptVersion,
		pub.generationKey,
		string(pub.status),
		now,
		pub.errorCode,
		job.APIKeyHash,
		job.Project,
		job.FilePath,
		"",
	)
	if err != nil {
		return errors.Wrap(err, "publish file summary")
	}
	return nil
}

// PluginSummaryInput carries a plugin-produced summary for a user file row.
type PluginSummaryInput struct {
	// ExpectedContentHash gates the write: the summary is published only when the
	// active row's content_hash still equals this value, so an older writer cannot
	// overwrite a newer generation (§4.5, P06).
	ExpectedContentHash string
	Summary             string
	WordCount           int
	Source              SummarySource
	Status              SummaryStatus
	Model               string
	PromptVersion       string
	GenerationKey       string
	ErrorCode           string
}

// PublishPluginSummary sets file-summary catalog metadata on an active user row from a
// non-RAG plugin (e.g. PageIndex), without routing through the RAG index worker. The
// write runs under the tenant mutation lock and is conditional on ExpectedContentHash
// so stale writers are rejected. It returns whether the summary was published (§4.5).
func (s *Service) PublishPluginSummary(ctx context.Context, auth AuthContext, project, path string, in PluginSummaryInput) (bool, error) {
	if err := s.validateAuth(auth); err != nil {
		return false, errors.WithStack(err)
	}
	if err := ValidateProject(project); err != nil {
		return false, errors.WithStack(err)
	}
	if err := ValidatePath(path); err != nil {
		return false, errors.WithStack(err)
	}
	var published bool
	err := s.withTenantLock(ctx, auth.APIKeyHash, func(tx *sql.Tx) error {
		var err error
		published, err = s.publishPluginSummaryTx(ctx, tx, auth, project, path, in)
		return errors.WithStack(err)
	})
	if err != nil {
		return false, errors.WithStack(err)
	}
	return published, nil
}

// publishPluginSummaryTx joins an existing authenticated tenant mutation.
func (s *Service) publishPluginSummaryTx(ctx context.Context, tx *sql.Tx, auth AuthContext, project, path string, in PluginSummaryInput) (bool, error) {
	var curHash string
	sel := `SELECT content_hash FROM mcp_files WHERE apikey_hash = ? AND project = ? AND path = ? AND system_owner = ? AND deleted = FALSE LIMIT 1`
	if s.isPostgres {
		sel += " FOR UPDATE"
	}
	scanErr := tx.QueryRowContext(ctx, rebindSQL(sel, s.isPostgres), auth.APIKeyHash, project, path, "").Scan(&curHash)
	if errors.Is(scanErr, sql.ErrNoRows) {
		return false, nil // row gone; nothing to publish
	}
	if scanErr != nil {
		return false, errors.Wrap(scanErr, "load content hash for plugin summary")
	}
	if in.ExpectedContentHash != "" && curHash != "" && curHash != in.ExpectedContentHash {
		return false, nil // stale writer
	}
	effHash := in.ExpectedContentHash
	if effHash == "" {
		effHash = curHash
	}
	now := s.clock()
	if _, execErr := tx.ExecContext(ctx,
		rebindSQL(`UPDATE mcp_files SET
			file_summary = ?, summary_content_hash = ?, summary_word_count = ?,
			summary_source = ?, summary_model = ?, summary_prompt_version = ?,
			summary_generation_key = ?, summary_status = ?, summary_updated_at = ?,
			summary_error_code = ?, content_hash = ?
		WHERE apikey_hash = ? AND project = ? AND path = ? AND system_owner = ? AND deleted = FALSE`, s.isPostgres),
		in.Summary, effHash, in.WordCount, string(in.Source), in.Model, in.PromptVersion, in.GenerationKey, string(in.Status), now, in.ErrorCode, effHash,
		auth.APIKeyHash, project, path, "",
	); execErr != nil {
		return false, errors.Wrap(execErr, "publish plugin summary")
	}
	return true, nil
}

// publishSummaryStandalone keeps the exact file revision check for publication.
// If the same incarnation, bytes and summary generation still need refreshing
// after a revision change, the existing deduplicated job must retry, not finish.
func (s *Service) publishSummaryStandalone(ctx context.Context, job FileIndexJob, version, generation string, pub summaryPublication) (retry bool, err error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, errors.Wrap(err, "begin summary refresh transaction")
	}
	defer func() { _ = tx.Rollback() }()
	active, err := s.checkActiveRAGFileTx(ctx, tx, job)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, errors.Wrap(err, "recheck active content hash for refresh")
	}
	if active.skipRAGIndex || active.summaryGenerationKey != generation ||
		(active.contentHash != "" && pub.contentHash != "" && active.contentHash != pub.contentHash) {
		return false, nil
	}
	if active.version != version {
		previousIncarnation, _, valid := strings.Cut(version, ":")
		currentIncarnation, _, currentValid := strings.Cut(active.version, ":")
		return valid && currentValid && previousIncarnation == currentIncarnation &&
			active.contentHash != "" && active.contentHash == pub.contentHash, nil
	}
	if err := s.publishSummaryTx(ctx, tx, job, pub, s.clock()); err != nil {
		return false, err
	}
	return false, errors.Wrap(tx.Commit(), "commit summary refresh transaction")
}

// enqueueSummaryRefreshTx enqueues a deduplicated SUMMARY_REFRESH job for a degraded
// summary. Dedup is keyed by (owner, project, path, content_hash, generation_key)
// across non-terminal states so repeated degraded publications coalesce (§4.6).
func (s *Service) enqueueSummaryRefreshTx(ctx context.Context, tx *sql.Tx, job FileIndexJob, pub summaryPublication, now time.Time) error {
	if !pub.enqueueRefresh {
		return nil
	}
	var cnt int
	if err := tx.QueryRowContext(ctx,
		rebindSQL(`SELECT COUNT(1) FROM mcp_file_index_jobs
		WHERE apikey_hash = ? AND project = ? AND file_path = ? AND operation = ? AND content_hash = ? AND summary_generation_key = ? AND system_owner = ? AND status IN (?, ?, ?)`, s.isPostgres),
		job.APIKeyHash, job.Project, job.FilePath, "SUMMARY_REFRESH", pub.contentHash, pub.generationKey, "",
		indexStatusPending, "processing", "waiting_auth",
	).Scan(&cnt); err != nil {
		return errors.Wrap(err, "check summary refresh dedup")
	}
	if cnt > 0 {
		return nil
	}
	backoff := s.settings.Index.RetryBackoff
	if backoff <= 0 {
		backoff = time.Second
	}
	return s.insertIndexJobTx(ctx, tx, FileIndexJob{
		APIKeyHash:    job.APIKeyHash,
		Project:       job.Project,
		FilePath:      job.FilePath,
		Operation:     "SUMMARY_REFRESH",
		FileUpdatedAt: job.FileUpdatedAt,
		CredentialID:  job.CredentialID,
		// "pending" here is the index-job lifecycle status (see index_worker.go), not
		// the SummaryStatus enum; the two domains share the word by coincidence.
		Status:               indexStatusPending, //nolint:goconst // job status, not SummaryStatusPending
		RetryCount:           0,
		AvailableAt:          now.Add(backoff),
		CreatedAt:            now,
		UpdatedAt:            now,
		ContentHash:          pub.contentHash,
		LastErrorCode:        pub.errorCode,
		SummaryGenerationKey: pub.generationKey,
	})
}
