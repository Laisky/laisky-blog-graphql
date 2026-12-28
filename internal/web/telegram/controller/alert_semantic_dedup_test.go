package telegram

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.mongodb.org/mongo-driver/bson/primitive"

	"github.com/Laisky/laisky-blog-graphql/internal/web/telegram/dao"
	"github.com/Laisky/laisky-blog-graphql/internal/web/telegram/model"
	"github.com/Laisky/laisky-blog-graphql/internal/web/telegram/service"
)

type semanticScenario struct {
	alertControllerScenario
	store *memorySemanticDedup
}

func (s *semanticScenario) ValidateTokenForAlertType(_ context.Context, _, name string) (*model.AlertTypes, error) {
	return &model.AlertTypes{ID: primitive.ObjectID{1}, Name: name}, nil
}

func semanticAlertBody(task string, status int) string {
	return fmt.Sprintf("logger: %sgo-ramjet.run_dynamic_web_crawler.verified_crawler_task%s\ntime: %s2026-12-26T10:55:21.040981858Z%s\nlevel: %serror%s\nmessage: %sverified crawler task failed%s\n"+
		"{\"source_service\":\"go-ramjet\",\"task_id\":%q,\"stage\":\"render\",\"category\":\"render_failed\",\"error_code\":\"render_failed\","+
		"\"target_hostname\":\"example.test\",\"upstream_status\":%d,"+
		"\"error\":\"crawler render: render_failed: verified renderer failed: fulfill renderer request: Invalid http status code or phrase (-32602)\"}", "`", "`", "`", "`", "`", "`", "`", "`", task, status)
}

func TestSemanticAlertDedupVariedIDs(t *testing.T) {
	enableAlertThrottle(t)
	svc := &semanticScenario{alertControllerScenario: alertControllerScenario{users: []*model.MonitorUsers{{UID: 11}}}}
	resolver := NewMutationResolver(svc)
	for _, task := range []string{"synthetic-task-1", "synthetic-task-2"} {
		_, err := resolver.TelegramMonitorAlert(context.Background(), "synthetic_type", "synthetic-token", semanticAlertBody(task, 419))
		require.NoError(t, err)
	}
	require.Len(t, svc.attempts, 1, "same error across task IDs should send once per hour")
	_, err := resolver.TelegramMonitorAlert(context.Background(), "synthetic_type", "synthetic-token", semanticAlertBody("synthetic-task-3", 429))
	require.NoError(t, err)
	require.Len(t, svc.attempts, 2, "distinct status must not be suppressed")
}

func TestSemanticAlertDedupPartialRetry(t *testing.T) {
	enableAlertThrottle(t)
	failing := true
	svc := &semanticScenario{alertControllerScenario: alertControllerScenario{
		users: []*model.MonitorUsers{{UID: 11}, {UID: 22}},
		send: func(_ context.Context, uid int, _ string) error {
			if uid == 22 && failing {
				failing = false
				return &service.AlertDeliveryError{RetryAfterSeconds: 1}
			}
			return nil
		},
	}}
	resolver := NewMutationResolver(svc)
	_, err := resolver.TelegramMonitorAlert(context.Background(), "synthetic_type", "synthetic-token", semanticAlertBody("synthetic-task-1", 419))
	require.Error(t, err)
	_, err = resolver.TelegramMonitorAlert(context.Background(), "synthetic_type", "synthetic-token", semanticAlertBody("synthetic-task-2", 419))
	require.NoError(t, err)
	require.Len(t, svc.attempts, 3, "retry only the recipient who was not ACKed")
	require.Equal(t, 22, svc.attempts[2].uid)
}

// memorySemanticDedup models the acknowledged-window state for resolver tests.
// Real PostgreSQL atomicity and time comparisons are covered by the native contracts.
type memorySemanticDedup struct {
	mu          sync.Mutex
	leases      map[string]string
	acked       map[string]bool
	failClaim   bool
	failFinish  bool
	blockClaim  bool
	blockFinish bool
}

func (d *memorySemanticDedup) Claim(ctx context.Context, key, token string) (dao.AlertDedupDecision, error) {
	if d.blockClaim {
		<-ctx.Done()
		return "", ctx.Err()
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.failClaim {
		return "", errors.New("synthetic storage failure")
	}
	if d.acked == nil {
		d.acked = make(map[string]bool)
		d.leases = make(map[string]string)
	}
	if d.acked[key] {
		return dao.AlertDedupSuppressed, nil
	}
	if d.leases[key] != "" {
		return dao.AlertDedupPending, nil
	}
	d.leases[key] = token
	return dao.AlertDedupClaimed, nil
}

func (d *memorySemanticDedup) Finish(ctx context.Context, key, token string, accepted bool) error {
	if d.blockFinish {
		<-ctx.Done()
		return ctx.Err()
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.failFinish || d.leases[key] != token {
		return errors.New("synthetic finalize failure")
	}
	delete(d.leases, key)
	d.acked[key] = accepted
	return nil
}

func (s *semanticScenario) AlertDedupStore() service.AlertDedupStore {
	if s.store == nil {
		s.store = new(memorySemanticDedup)
	}
	return s.store
}

func TestSemanticAlertFingerprintKeepsMeaningfulDifferences(t *testing.T) {
	baseline := semanticAlertBody("task-a", 419)
	fp := semanticAlertFingerprint(baseline)
	require.NotEmpty(t, fp)
	other := strings.Replace(semanticAlertBody("task-b", 419), "2026-12-26T10:55:21.040981858Z", "2026-12-26T11:30:00Z", 1)
	require.Equal(t, fp, semanticAlertFingerprint(other))
	other = strings.Replace(other, "\"task_id\":\"task-b\"", "\"task_id\":\"task-c\",\"request_id\":\"random\",\"trace_id\":\"random\",\"duration_ms\":999", 1)
	require.Equal(t, fp, semanticAlertFingerprint(other))
	for _, changed := range []string{
		semanticAlertBody("task-a", 429),
		strings.Replace(baseline, "example.test", "different.test", 1),
		strings.Replace(baseline, "render_failed", "different_category", 1),
		strings.Replace(baseline, "Invalid http status code or phrase (-32602)", "browser startup failed (-32603)", 1),
		strings.Replace(baseline, "go-ramjet.run_dynamic_web_crawler", "other.service", 1),
		strings.Replace(baseline, "level: \x60error\x60", "level: \x60warn\x60", 1),
	} {
		require.NotEmpty(t, semanticAlertFingerprint(changed))
		require.NotEqual(t, fp, semanticAlertFingerprint(changed))
	}
	require.Empty(t, semanticAlertFingerprint(strings.Replace(baseline, "\"upstream_status\":419", "\"upstream_status\":419,\"upstream_status\":429", 1)))
	require.Empty(t, semanticAlertFingerprint("opaque alert; distinct meaning not safely classified"))
	require.Empty(t, semanticAlertFingerprint(strings.Replace(baseline, "\"upstream_status\":419", "\"upstream_status\":null", 1)))
	require.Empty(t, semanticAlertFingerprint(baseline+"invalid trailing bytes"))
}

func TestSemanticAlertFingerprintKnownRendererResourceFamily(t *testing.T) {
	body := semanticAlertBody("task-a", 419)
	old := "verified renderer failed: fulfill renderer request: Invalid http status code or phrase (-32602)"
	start := "initialize isolated renderer browser: chrome failed to start:"
	threadA := strings.Replace(body, old, start+"\\nruntime: failed to create new OS thread (have 5 already; errno=11)\\n"+strings.Repeat("a", 600), 1)
	threadB := strings.Replace(body, old, start+"\\npthread_create: Resource temporarily unavailable (11)\\n"+strings.Repeat("b", 650), 1)
	require.NotEmpty(t, semanticAlertFingerprint(threadA))
	require.Equal(t, semanticAlertFingerprint(threadA), semanticAlertFingerprint(threadB))
	require.NotEqual(t, semanticAlertFingerprint(body), semanticAlertFingerprint(threadA))
	require.Empty(t, semanticAlertFingerprint(strings.Replace(threadA, "errno=11", "errno=12", 1)))
}

func TestSemanticAlertCloudIncidentStateAndIdentity(t *testing.T) {
	base := &cloudMonitoringIncident{IncidentID: "synthetic-inc-1", State: "open", Severity: "Critical", PolicyName: "policy", ConditionName: "check", ResourceDisplayName: "gateway"}
	fp := cloudIncidentFingerprint(base, "prod")
	require.NotEmpty(t, fp)
	diff := *base
	diff.Summary = "different current sample"
	diff.StartedAt = 100
	require.Equal(t, fp, cloudIncidentFingerprint(&diff, "prod"))
	diff.State = "closed"
	require.NotEqual(t, fp, cloudIncidentFingerprint(&diff, "prod"))
	diff = *base
	diff.IncidentID = "synthetic-inc-2"
	require.NotEqual(t, fp, cloudIncidentFingerprint(&diff, "prod"))
	require.NotEqual(t, fp, cloudIncidentFingerprint(base, "stage"))
	diff = *base
	diff.test = true
	require.Empty(t, cloudIncidentFingerprint(&diff, "prod"))
}

func TestSemanticAlertDedupFailureDoesNotSuppress(t *testing.T) {
	enableAlertThrottle(t)
	for _, mode := range []string{"store_unavailable", "provider_unconfirmed", "finalize_failure", "pending"} {
		t.Run(mode, func(t *testing.T) {
			store := &memorySemanticDedup{failClaim: mode == "store_unavailable", failFinish: mode == "finalize_failure" || mode == "pending"}
			svc := &semanticScenario{store: store, alertControllerScenario: alertControllerScenario{users: []*model.MonitorUsers{{UID: 11}}}}
			if mode == "provider_unconfirmed" {
				first := true
				svc.send = func(context.Context, int, string) error {
					if first {
						first = false
						return &service.AlertDeliveryError{Unconfirmed: true}
					}
					return nil
				}
			}
			resolver := NewMutationResolver(svc)
			_, err := resolver.TelegramMonitorAlert(context.Background(), "synthetic_type", "synthetic-token", semanticAlertBody("task-1", 419))
			if mode == "provider_unconfirmed" {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
			require.Len(t, svc.attempts, 1)
			_, err = resolver.TelegramMonitorAlert(context.Background(), "synthetic_type", "synthetic-token", semanticAlertBody("task-2", 419))
			if mode == "finalize_failure" || mode == "pending" {
				var fanout *AlertFanoutError
				require.ErrorAs(t, err, &fanout)
				require.Equal(t, 1, fanout.Pending)
				require.Zero(t, fanout.Accepted)
				require.Zero(t, fanout.Suppressed)
				require.Len(t, svc.attempts, 1, "in-flight ambiguity must not be reported as success")
				return
			}
			require.NoError(t, err)
			require.Len(t, svc.attempts, 2)
		})
	}
}

// TestSemanticAlertURLTargetsRemainIndependent verifies actual recipient delivery,
// not just a hash comparison, when a source reports only its absolute URL.
func TestSemanticAlertURLTargetsRemainIndependent(t *testing.T) {
	for _, routeField := range []string{"", "route", "http.route"} {
		t.Run(routeField, func(t *testing.T) {
			enableAlertThrottle(t)
			svc := &semanticScenario{alertControllerScenario: alertControllerScenario{users: []*model.MonitorUsers{{UID: 11}}}}
			resolver := NewMutationResolver(svc)
			body := func(raw string) string {
				fields := fmt.Sprintf(`"url":%q`, raw)
				if routeField != "" {
					fields += fmt.Sprintf(`,%q:"/api/status"`, routeField)
				}
				return strings.Replace(semanticAlertBody("task", 419), `"target_hostname":"example.test"`, fields, 1)
			}
			for _, raw := range []string{"https://alpha.test/api/status", "https://beta.test/api/status"} {
				_, err := resolver.TelegramMonitorAlert(context.Background(), "synthetic_type", "synthetic-token", body(raw))
				require.NoError(t, err)
			}
			require.Len(t, svc.attempts, 2, "a distinct URL target must have its own provider acknowledgement")
			_, err := resolver.TelegramMonitorAlert(context.Background(), "synthetic_type", "synthetic-token", body("https://ALPHA.test:443/api/status"))
			require.NoError(t, err)
			require.Len(t, svc.attempts, 2, "canonical equivalent destination deduplicates")
			for _, raw := range []string{"http://alpha.test/api/status", "https://alpha.test:8443/api/status"} {
				_, err = resolver.TelegramMonitorAlert(context.Background(), "synthetic_type", "synthetic-token", body(raw))
				require.NoError(t, err)
			}
			require.Len(t, svc.attempts, 4, "scheme and nondefault port are distinct")
		})
	}
}

// TestSemanticAlertDedupStorageDeadlinePreservesFanout reproduces optional
// storage consuming the caller deadline despite a healthy Telegram provider.
func TestSemanticAlertDedupStorageDeadlinePreservesFanout(t *testing.T) {
	for _, mode := range []string{"claim", "finish"} {
		t.Run(mode, func(t *testing.T) {
			enableAlertThrottle(t)
			store := &memorySemanticDedup{blockClaim: mode == "claim", blockFinish: mode == "finish"}
			svc := &semanticScenario{store: store, alertControllerScenario: alertControllerScenario{
				users: []*model.MonitorUsers{{UID: 11}, {UID: 22}, {UID: 33}},
				send:  func(ctx context.Context, _ int, _ string) error { return ctx.Err() },
			}}
			resolver := NewMutationResolver(svc)
			ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
			defer cancel()
			_, err := resolver.TelegramMonitorAlert(ctx, "synthetic_type", "synthetic-token", semanticAlertBody("task", 419))
			require.NoError(t, err, "optional state must reserve time for ordinary delivery")
			require.Len(t, svc.attempts, 3)
		})
	}
}

func TestSemanticAlertAmbiguousURLsFailOpen(t *testing.T) {
	for _, url := range []string{"https://user:password@alpha.test/api/status", "https://alpha.test/api/status?target=dynamic", "ftp://alpha.test/api/status", "//alpha.test/api/status", "https://alpha.test:99999/api/status", "not-a-url"} {
		body := strings.Replace(semanticAlertBody("task", 419), `"target_hostname":"example.test"`, fmt.Sprintf(`"route":"/api/status","url":%q`, url), 1)
		require.Empty(t, semanticAlertFingerprint(body), url)
	}
}

func TestSemanticAlertRelativeStatusRouteRemainsClassifiable(t *testing.T) {
	body := strings.Replace(semanticAlertBody("task", 419), `"target_hostname":"example.test"`, `"url":"/api/status"`, 1)
	first := semanticAlertFingerprint(body)
	require.NotEmpty(t, first)
	require.Equal(t, first, semanticAlertFingerprint(strings.Replace(body, `"task_id":"task"`, `"task_id":"another"`, 1)))
	require.Empty(t, semanticAlertFingerprint(strings.Replace(body, "/api/status", "/unknown/path", 1)))
}
