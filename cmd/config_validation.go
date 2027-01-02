package cmd

import (
	"fmt"
	"math"
	"net/url"
	"sort"
	"strconv"
	"strings"

	errors "github.com/Laisky/errors/v2"
	gconfig "github.com/Laisky/go-config/v2"

	"github.com/Laisky/laisky-blog-graphql/internal/library/ssoredirect"
	mcpauth "github.com/Laisky/laisky-blog-graphql/internal/mcp/auth"
	"github.com/Laisky/laisky-blog-graphql/internal/mcp/userrequests"
	"github.com/Laisky/laisky-blog-graphql/library/clientip"
)

const (
	ssoUserStoreMongo  = "mongo"
	ssoUserStoreOneAPI = "oneapi"
)

// configGetter retrieves raw configuration values by dotted key path.
type configGetter func(key string) any

// validateStartupConfig validates startup configuration from the shared config source.
// It returns an error when any configured value is malformed or violates constraints.
func validateStartupConfig() error {
	return validateStartupConfigWithGetter(func(key string) any {
		return gconfig.S.Get(key)
	})
}

// validateStartupConfigWithGetter validates startup configuration via a key-value getter.
// It accepts a value getter and returns nil when all configured values are valid.
func validateStartupConfigWithGetter(get configGetter) error {
	if get == nil {
		return errors.New("config getter is nil")
	}

	validationErrs := make([]string, 0)

	validateRedisConfig(get, &validationErrs)
	validateMCPDatabaseConfig(get, &validationErrs)
	validateUploadMetadataConfig(get, &validationErrs)
	validateMonitorConfig(get, &validationErrs)
	validateMCPToolsConfig(get, &validationErrs)
	validateRAGConfig(get, &validationErrs)
	validateUserRequestsConfig(get, &validationErrs)
	validateFileIOConfig(get, &validationErrs)
	validateMCPMemoryConfig(get, &validationErrs)
	validateWebsearchConfig(get, &validationErrs)
	validateWebSiteConfig(get, &validationErrs)
	validateClientIdentityConfig(get, &validationErrs)
	validateSSOConfig(get, &validationErrs)
	validateSSORedirectConfig(get, &validationErrs)
	validateOpenAIConfig(get, &validationErrs)
	validateMCPIngressConfig(get, &validationErrs)

	if len(validationErrs) == 0 {
		return nil
	}

	return errors.Errorf("invalid configuration:\n - %s", strings.Join(validationErrs, "\n - "))
}

// validateClientIdentityConfig validates the trusted-proxy policy and the
// adaptive-authentication bounds, so a mistyped proxy network fails startup
// instead of silently trusting more or fewer peers than intended.
func validateClientIdentityConfig(get configGetter, errs *[]string) {
	if _, err := clientip.LoadPolicy(clientip.ConfigGetter(get)); err != nil {
		appendValidationErrorf(errs, "%s", err.Error())
	}

	for _, key := range []string{
		"settings.web.turnstile.risk.account_failure_threshold",
		"settings.web.turnstile.risk.max_tracked_accounts",
		"settings.web.turnstile.risk.max_tracked_clients",
	} {
		validateOptionalIntMin(get, key, 0, errs)
	}
	validateTurnstilePairs(get, errs)
	validateTurnstileSecretSelection(get, errs)
}

// validateTurnstilePairs requires each configured widget and verifier to be
// present together. Validate every pair before fallback selection: even a
// non-default site can be selected by its host and must render its challenge.
func validateTurnstilePairs(get configGetter, errs *[]string) {
	validateTurnstilePair("settings.web.turnstile", "site_key", "secret_key",
		get("settings.web.turnstile.site_key"), get("settings.web.turnstile.secret_key"), errs)
	sites := toStringMap(get("settings.web.sites"))
	keys := make([]string, 0, len(sites))
	for key := range sites {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		site := toStringMap(sites[key])
		if site == nil {
			continue
		}
		validateTurnstilePair("settings.web.sites."+key, "turnstile_site_key", "turnstile_secret_key",
			site["turnstile_site_key"], site["turnstile_secret_key"], errs)
	}
}

// validateTurnstilePair validates types and completeness without exposing keys.
func validateTurnstilePair(base, siteKeyName, secretKeyName string, rawSiteKey, rawSecretKey any, errs *[]string) {
	values := [2]string{}
	valid := true
	for i, item := range []struct {
		name string
		raw  any
	}{{siteKeyName, rawSiteKey}, {secretKeyName, rawSecretKey}} {
		if item.raw == nil {
			continue
		}
		value, err := parseStrictString(item.raw)
		if err != nil {
			appendValidationErrorf(errs, "%s.%s must be a string", base, item.name)
			valid = false
			continue
		}
		values[i] = strings.TrimSpace(value)
	}
	if valid && (values[0] == "") != (values[1] == "") {
		appendValidationErrorf(errs, "%s: %s and %s must both be set or both be unset", base, siteKeyName, secretKeyName)
	}
}

// validateTurnstileSecretSelection rejects a Turnstile configuration in which
// a request for a host that matches no site would have no unambiguous pair:
// several sites carry secrets, none of them is marked default, and there is no
// global settings.web.turnstile.secret_key. The gate never falls back to "no
// challenge" for such a host, so the operator must say which pair applies.
func validateTurnstileSecretSelection(get configGetter, errs *[]string) {
	if global, _ := parseStrictString(get("settings.web.turnstile.secret_key")); strings.TrimSpace(global) != "" {
		return
	}
	sites := toStringMap(get("settings.web.sites"))
	withSecret := make([]string, 0, len(sites))
	for siteKey, siteVal := range sites {
		siteCfg := toStringMap(siteVal)
		if siteCfg == nil {
			continue
		}
		secret, _ := parseStrictString(siteCfg["turnstile_secret_key"])
		if strings.TrimSpace(secret) == "" {
			continue
		}
		if isDefault, ok := parseStrictBool(siteCfg["default"]); ok && isDefault {
			return
		}
		withSecret = append(withSecret, siteKey)
	}
	if len(withSecret) > 1 {
		sort.Strings(withSecret)
		appendValidationErrorf(errs,
			"settings.web.sites %s all set turnstile_secret_key but none is default: true and settings.web.turnstile.secret_key is unset, "+
				"so requests for other hosts have no unambiguous Turnstile pair; mark one site default or set the global pair",
			strings.Join(withSecret, ", "))
	}
}

// validateSSOConfig validates the selected SSO user store and OneAPI database
// connection settings.
func validateSSOConfig(get configGetter, errs *[]string) {
	validateOptionalStringOneOf(get, "settings.web.sso.user_store", []string{ssoUserStoreMongo, ssoUserStoreOneAPI}, errs)
	userStore, _ := parseStrictString(get("settings.web.sso.user_store"))
	if strings.ToLower(strings.TrimSpace(userStore)) != ssoUserStoreOneAPI {
		return
	}

	driver, driverErr := parseStrictString(get("settings.db.oneapi.driver"))
	driver = strings.ToLower(strings.TrimSpace(driver))
	if driverErr != nil || (driver != "postgres" && driver != "postgresql" && driver != "mysql" && driver != "sqlite") {
		appendValidationErrorf(errs, "settings.db.oneapi.driver must be one of [postgres, mysql, sqlite]")
	} else if driver == "sqlite" {
		validateRequiredConfigString(get, "settings.db.oneapi.sqlite_path", errs)
	} else {
		validateRequiredConfigString(get, "settings.db.oneapi.dsn", errs)
	}

	validateOptionalIntMin(get, "settings.db.oneapi.sqlite_busy_timeout_ms", 1, errs)
	validateOptionalIntMin(get, "settings.db.oneapi.max_idle_conns", 1, errs)
	validateOptionalIntMin(get, "settings.db.oneapi.max_open_conns", 1, errs)
	validateOptionalIntMin(get, "settings.db.oneapi.conn_max_lifetime_seconds", 1, errs)

	idle, idleErr := parseStrictInt(get("settings.db.oneapi.max_idle_conns"))
	open, openErr := parseStrictInt(get("settings.db.oneapi.max_open_conns"))
	if idleErr == nil && openErr == nil && idle > open {
		appendValidationErrorf(errs, "settings.db.oneapi.max_idle_conns must be <= settings.db.oneapi.max_open_conns")
	}
}

// validateSSORedirectConfig validates the legacy bearer handoff switch and the registered
// code-flow clients with the same parser the issuer uses at request time.
func validateSSORedirectConfig(get configGetter, errs *[]string) {
	if _, err := ssoredirect.Parse(get(ssoredirect.ConfigKeyLegacyTokenRedirect), get(ssoredirect.ConfigKeyClients)); err != nil {
		appendValidationErrorf(errs, "%s", err.Error())
	}
}

func validateRequiredConfigString(get configGetter, key string, errs *[]string) {
	value, err := parseStrictString(get(key))
	if err != nil || strings.TrimSpace(value) == "" {
		appendValidationErrorf(errs, "%s must be a non-empty string", key)
	}
}

// validateRedisConfig validates redis-related startup configuration values.
// It accepts a getter and an error collector pointer and appends validation errors.
func validateRedisConfig(get configGetter, errs *[]string) {
	validateOptionalIntMin(get, "settings.db.redis.db", 0, errs)
}

// validateMCPToolsConfig validates MCP tool toggles.
// It accepts a getter and an error collector pointer and appends validation errors.
func validateMCPToolsConfig(get configGetter, errs *[]string) {
	keys := []string{
		"settings.mcp.tools.web_search.enabled",
		"settings.mcp.tools.web_fetch.enabled",
		"settings.mcp.tools.ask_user.enabled",
		"settings.mcp.tools.get_user_request.enabled",
		"settings.mcp.tools.extract_key_info.enabled",
		"settings.mcp.tools.file_io.enabled",
		"settings.mcp.tools.memory.enabled",
		"settings.mcp.tools.mcp_pipe.enabled",
	}

	for _, key := range keys {
		validateOptionalBool(get, key, errs)
	}
}

// validateMCPIngressConfig refuses disabled API key validation in prod mode
// and validation budgets that would defeat themselves, and checks the public
// origin that Bearer challenges advertise.
func validateMCPIngressConfig(get configGetter, errs *[]string) {
	debug, _ := parseStrictBool(get("debug"))
	validation := mcpauth.LoadValidationSettings(get)
	if err := mcpauth.CheckValidationMode(validation, debug); err != nil {
		appendValidationErrorf(errs, "%s", err.Error())
	}
	if err := mcpauth.CheckValidationBounds(validation); err != nil {
		appendValidationErrorf(errs, "%s", err.Error())
	}
	if _, err := mcpauth.LoadPublicOrigin(get); err != nil {
		appendValidationErrorf(errs, "%s", err.Error())
	}
}

// validateMCPMemoryConfig validates MCP-native memory settings.
// It accepts a getter and an error collector pointer and appends validation errors.
func validateMCPMemoryConfig(get configGetter, errs *[]string) {
	validateOptionalIntMin(get, "settings.mcp.tools.memory.recent_context_items", 1, errs)
	validateOptionalIntMin(get, "settings.mcp.tools.memory.recall_facts_limit", 1, errs)
	validateOptionalIntMin(get, "settings.mcp.tools.memory.search_limit", 1, errs)
	validateOptionalFloatRange(get, "settings.mcp.tools.memory.compact_threshold", 0, 1, false, false, errs)
	validateOptionalIntMin(get, "settings.mcp.tools.memory.l1_retention_days", 1, errs)
	validateOptionalIntMin(get, "settings.mcp.tools.memory.l2_retention_days", 1, errs)
	validateOptionalIntMin(get, "settings.mcp.tools.memory.compaction_min_age_hours", 1, errs)
	validateOptionalIntMin(get, "settings.mcp.tools.memory.summary_refresh_interval_minutes", 1, errs)
	validateOptionalIntMin(get, "settings.mcp.tools.memory.max_processed_turns", 1, errs)

	validateOptionalBool(get, "settings.mcp.tools.memory.heuristic.enabled", errs)
	validateOptionalStringNonEmpty(get, "settings.mcp.tools.memory.heuristic.model", errs)
	validateOptionalURL(get, "settings.mcp.tools.memory.heuristic.base_url", errs)
	validateOptionalIntMin(get, "settings.mcp.tools.memory.heuristic.timeout_ms", 1, errs)
	validateOptionalIntMin(get, "settings.mcp.tools.memory.heuristic.max_output_tokens", 1, errs)
	// pageindex stays accepted as a stale value: the plugin is disabled, and
	// newMCPFileManager routes such a default to rag with a warning.
	validateOptionalStringOneOf(get, "settings.mcp.tools.memory.default_plugin", []string{"rag", "pageindex"}, errs)
}

// validateRAGConfig validates extract_key_info configuration.
// It accepts a getter and an error collector pointer and appends validation errors.
func validateRAGConfig(get configGetter, errs *[]string) {
	validateOptionalBool(get, "settings.mcp.tools.extract_key_info.enabled", errs)
	validateOptionalIntMin(get, "settings.mcp.tools.extract_key_info.top_k_default", 1, errs)
	validateOptionalIntMin(get, "settings.mcp.tools.extract_key_info.top_k_limit", 1, errs)
	validateOptionalIntMin(get, "settings.mcp.tools.extract_key_info.max_materials_size", 1, errs)
	validateOptionalIntMin(get, "settings.mcp.tools.extract_key_info.max_chunk_chars", 201, errs)
	validateOptionalFloatPositive(get, "settings.mcp.tools.extract_key_info.semantic_weight", errs)
	validateOptionalFloatPositive(get, "settings.mcp.tools.extract_key_info.lexical_weight", errs)
}

// validateUserRequestsConfig validates get_user_request retention configuration.
// It accepts a getter and an error collector pointer and appends validation errors.
func validateUserRequestsConfig(get configGetter, errs *[]string) {
	validateOptionalIntMin(get, "settings.mcp.tools.user_requests.retention_days", 1, errs)
	validateOptionalIntMin(get, "settings.mcp.tools.user_requests.retention_sweep_seconds", 1, errs)
	validateOptionalStringOneOf(get, "settings.mcp.tools.user_requests.images.lifecycle_mode",
		[]string{userrequests.LifecycleModeManage, userrequests.LifecycleModeVerify}, errs)
	validateOptionalIntMin(get, "settings.mcp.tools.user_requests.images.lifecycle_check_seconds", 0, errs)
	// Neither has a fallback: a non-positive value disables the multipart
	// path and leaves the image memory envelope unbounded.
	validateOptionalIntMin(get, "settings.mcp.tools.user_requests.images.max_per_request", 1, errs)
	validateOptionalInt64Min(get, "settings.mcp.tools.user_requests.images.per_image_max_bytes", 1, errs)
}

// validateFileIOConfig validates FileIO-related configuration.
// It accepts a getter and an error collector pointer and appends validation errors.
func validateFileIOConfig(get configGetter, errs *[]string) {
	validateFileIOConfigAtPrefix(get, "settings.mcp.files", errs)
	validateFileIOConfigAtPrefix(get, "settings.mcp.tools.memory.plugins.rag", errs)
	validateFileIOSecurityKEKs(get, "settings.mcp.files", errs)
	validateFileIOSecurityKEKs(get, "settings.mcp.tools.memory.plugins.rag", errs)
	validateFileIOLimitRelations(get, "settings.mcp.files", errs)
	validateFileIOLimitRelations(get, "settings.mcp.tools.memory.plugins.rag", errs)
}

// validateFileIOConfigAtPrefix validates one file plugin config subtree.
func validateFileIOConfigAtPrefix(get configGetter, prefix string, errs *[]string) {
	validateOptionalBool(get, joinConfigKey(prefix, "allow_root_wipe"), errs)
	validateOptionalInt64Min(get, joinConfigKey(prefix, "max_payload_bytes"), 1, errs)
	validateOptionalInt64Min(get, joinConfigKey(prefix, "max_file_bytes"), 1, errs)
	validateOptionalInt64Min(get, joinConfigKey(prefix, "max_tenant_bytes"), 1, errs)
	validateOptionalInt64Min(get, joinConfigKey(prefix, "max_tenant_files"), 1, errs)
	validateOptionalIntMin(get, joinConfigKey(prefix, "list_limit_default"), 1, errs)
	validateOptionalIntMin(get, joinConfigKey(prefix, "list_limit_max"), 1, errs)
	validateOptionalIntMin(get, joinConfigKey(prefix, "delete_retention_days"), 1, errs)

	validateOptionalBool(get, joinConfigKey(prefix, "search.enabled"), errs)
	validateOptionalIntMin(get, joinConfigKey(prefix, "search.limit_default"), 1, errs)
	validateOptionalIntMin(get, joinConfigKey(prefix, "search.limit_max"), 1, errs)
	validateOptionalIntMin(get, joinConfigKey(prefix, "search.vector_candidates"), 1, errs)
	validateOptionalIntMin(get, joinConfigKey(prefix, "search.bm25_candidates"), 1, errs)
	validateOptionalFloatPositive(get, joinConfigKey(prefix, "search.fallback.semantic_weight"), errs)
	validateOptionalFloatPositive(get, joinConfigKey(prefix, "search.fallback.lexical_weight"), errs)
	validateOptionalIntMin(get, joinConfigKey(prefix, "search.rerank.timeout_ms"), 1, errs)
	validateOptionalURL(get, joinConfigKey(prefix, "search.rerank.endpoint"), errs)

	validateOptionalIntMin(get, joinConfigKey(prefix, "index.workers"), 1, errs)
	validateOptionalIntMin(get, joinConfigKey(prefix, "index.batch_size"), 1, errs)
	validateOptionalIntMin(get, joinConfigKey(prefix, "index.chunk_bytes"), 1, errs)
	validateOptionalStringNonEmpty(get, joinConfigKey(prefix, "index.summary.model"), errs)
	validateOptionalURL(get, joinConfigKey(prefix, "index.summary.base_url"), errs)
	validateOptionalIntMin(get, joinConfigKey(prefix, "index.summary.timeout_ms"), 1, errs)
	validateOptionalIntMin(get, joinConfigKey(prefix, "index.retry_backoff_ms"), 1, errs)
	validateOptionalIntMin(get, joinConfigKey(prefix, "index.slo_p95_seconds"), 1, errs)
	validateOptionalIntMin(get, joinConfigKey(prefix, "index.retry_max"), 0, errs)

	validateOptionalIntMin(get, joinConfigKey(prefix, "security.credential_cache_ttl_seconds"), 1, errs)
}

// validateWebsearchConfig validates web search engine configuration.
// It accepts a getter and an error collector pointer and appends validation errors.
func validateWebsearchConfig(get configGetter, errs *[]string) {
	validateOptionalIntMin(get, "settings.websearch.max_retry", 0, errs)

	rawEngines := get("settings.websearch.engines")
	if rawEngines == nil {
		return
	}

	engines := toStringMap(rawEngines)
	if engines == nil {
		appendValidationErrorf(errs, "settings.websearch.engines must be an object")
		return
	}

	for engineName, engineVal := range engines {
		engineCfg := toStringMap(engineVal)
		if engineCfg == nil {
			appendValidationErrorf(errs, "settings.websearch.engines.%s must be an object", engineName)
			continue
		}

		enabled := false
		if enabledVal, ok := engineCfg["enabled"]; ok {
			parsed, parseOK := parseStrictBool(enabledVal)
			if !parseOK {
				appendValidationErrorf(errs, "settings.websearch.engines.%s.enabled must be a boolean", engineName)
			} else {
				enabled = parsed
			}
		}

		if priorityVal, ok := engineCfg["priority"]; ok {
			if _, parseErr := parseStrictInt(priorityVal); parseErr != nil {
				appendValidationErrorf(errs, "settings.websearch.engines.%s.priority must be an integer >= 1", engineName)
			} else if priority, _ := parseStrictInt(priorityVal); priority < 1 {
				appendValidationErrorf(errs, "settings.websearch.engines.%s.priority must be >= 1", engineName)
			}
		}

		if !enabled {
			continue
		}

		var engineType string
		if typeVal, ok := engineCfg["type"]; ok {
			if s, isStr := typeVal.(string); isStr && s != "" {
				engineType = s
			} else {
				appendValidationErrorf(errs, "settings.websearch.engines.%s.type must be a non-empty string", engineName)
				continue
			}
		} else {
			// backward compatibility: use engine name as type if not specified
			engineType = engineName
		}

		prefix := fmt.Sprintf("settings.websearch.engines.%s", engineName)
		switch engineType {
		case "google":
			validateRequiredStringInMap(errs, engineCfg, prefix+".api_key")
			validateRequiredStringInMap(errs, engineCfg, prefix+".cx")
		case "serp_google":
			validateRequiredStringInMap(errs, engineCfg, prefix+".api_key")
		case "firecrawl":
			validateRequiredStringInMap(errs, engineCfg, prefix+".api_key")
		default:
			appendValidationErrorf(errs, "settings.websearch.engines.%s.type has unknown value %q", engineName, engineType)
		}
	}
}

// validateWebSiteConfig validates web prefix and site routing configuration.
// It accepts a getter and an error collector pointer and appends validation errors.
func validateWebSiteConfig(get configGetter, errs *[]string) {
	validateOptionalPathPrefix(get, "settings.web.url_prefix", errs)
	validateOptionalPathPrefix(get, "settings.web.public_url_prefix", errs)

	rawSites := get("settings.web.sites")
	if rawSites == nil {
		return
	}

	sites := toStringMap(rawSites)
	if sites == nil {
		appendValidationErrorf(errs, "settings.web.sites must be an object")
		return
	}

	for siteKey, siteVal := range sites {
		siteCfg := toStringMap(siteVal)
		if siteCfg == nil {
			appendValidationErrorf(errs, "settings.web.sites.%s must be an object", siteKey)
			continue
		}

		if hostVal, ok := siteCfg["host"]; ok {
			host, parseErr := parseStrictString(hostVal)
			if parseErr != nil || !isValidHost(host) {
				appendValidationErrorf(errs, "settings.web.sites.%s.host must be a valid host", siteKey)
			}
		}

		if routerVal, ok := siteCfg["router"]; ok {
			router, parseErr := parseStrictString(routerVal)
			if parseErr != nil {
				appendValidationErrorf(errs, "settings.web.sites.%s.router must be a string", siteKey)
			} else if normalized := strings.ToLower(strings.TrimSpace(router)); normalized != "mcp" && normalized != "sso" {
				appendValidationErrorf(errs, "settings.web.sites.%s.router must be one of [mcp, sso]", siteKey)
			}
		}

		if basePathVal, ok := siteCfg["public_base_path"]; ok {
			basePath, parseErr := parseStrictString(basePathVal)
			if parseErr != nil {
				appendValidationErrorf(errs, "settings.web.sites.%s.public_base_path must be a string path", siteKey)
			} else if !isValidBasePath(basePath) {
				appendValidationErrorf(errs, "settings.web.sites.%s.public_base_path must be empty or start with '/'", siteKey)
			}
		}
	}
}

// validateOpenAIConfig validates OpenAI-related endpoint and model configuration.
// It accepts a getter and an error collector pointer and appends validation errors.
func validateOpenAIConfig(get configGetter, errs *[]string) {
	validateOptionalStringNonEmpty(get, "settings.openai.embedding_model", errs)
	validateOptionalURL(get, "settings.openai.base_url", errs)
}

// validateFileIOSecurityKEKs validates encryption_keks constraints for FileIO security settings.
// It accepts a getter and an error collector pointer and appends validation errors.
func validateFileIOSecurityKEKs(get configGetter, prefix string, errs *[]string) {
	raw := get(joinConfigKey(prefix, "security.encryption_keks"))
	if raw == nil {
		return
	}

	keks := toStringMap(raw)
	if keks == nil {
		appendValidationErrorf(errs, "%s must be an object", joinConfigKey(prefix, "security.encryption_keks"))
		return
	}

	for rawID, rawSecret := range keks {
		if _, parseErr := strconv.ParseUint(strings.TrimSpace(rawID), 10, 16); parseErr != nil {
			appendValidationErrorf(errs, "%s.%s must use a uint16 key id", joinConfigKey(prefix, "security.encryption_keks"), rawID)
			continue
		}

		secret, parseErr := parseStrictString(rawSecret)
		if parseErr != nil {
			appendValidationErrorf(errs, "%s.%s must be a string", joinConfigKey(prefix, "security.encryption_keks"), rawID)
			continue
		}

		if len(strings.TrimSpace(secret)) <= 16 {
			appendValidationErrorf(errs, "%s.%s must be longer than 16 characters", joinConfigKey(prefix, "security.encryption_keks"), rawID)
		}
	}
}

// validateFileIOLimitRelations validates relational constraints across FileIO limit values.
// It accepts a getter and an error collector pointer and appends validation errors.
func validateFileIOLimitRelations(get configGetter, prefix string, errs *[]string) {
	listDefaultKey := joinConfigKey(prefix, "list_limit_default")
	listMaxKey := joinConfigKey(prefix, "list_limit_max")
	listDefaultRaw := get(listDefaultKey)
	listMaxRaw := get(listMaxKey)
	if listDefaultRaw != nil && listMaxRaw != nil {
		listDefault, defaultErr := parseStrictInt(listDefaultRaw)
		listMax, maxErr := parseStrictInt(listMaxRaw)
		if defaultErr == nil && maxErr == nil && listDefault > listMax {
			appendValidationErrorf(errs, "%s must be <= %s", listDefaultKey, listMaxKey)
		}
	}

	searchDefaultKey := joinConfigKey(prefix, "search.limit_default")
	searchMaxKey := joinConfigKey(prefix, "search.limit_max")
	searchDefaultRaw := get(searchDefaultKey)
	searchMaxRaw := get(searchMaxKey)
	if searchDefaultRaw != nil && searchMaxRaw != nil {
		searchDefault, defaultErr := parseStrictInt(searchDefaultRaw)
		searchMax, maxErr := parseStrictInt(searchMaxRaw)
		if defaultErr == nil && maxErr == nil && searchDefault > searchMax {
			appendValidationErrorf(errs, "%s must be <= %s", searchDefaultKey, searchMaxKey)
		}
	}
}

// validateOptionalStringOneOf validates an optionally configured string enum.
func validateOptionalStringOneOf(get configGetter, key string, allowed []string, errs *[]string) {
	raw := get(key)
	if raw == nil {
		return
	}

	value, parseErr := parseStrictString(raw)
	if parseErr != nil {
		appendValidationErrorf(errs, "%s must be a string", key)
		return
	}

	normalized := strings.ToLower(strings.TrimSpace(value))
	for _, candidate := range allowed {
		if normalized == candidate {
			return
		}
	}

	appendValidationErrorf(errs, "%s must be one of [%s]", key, strings.Join(allowed, ", "))
}

// joinConfigKey joins a dotted config prefix and suffix.
func joinConfigKey(prefix, suffix string) string {
	if prefix == "" {
		return suffix
	}
	if suffix == "" {
		return prefix
	}

	return prefix + "." + suffix
}

// validateOptionalBool validates an optionally configured boolean key.
// It accepts a getter, the key, and an error collector pointer and appends validation errors.
func validateOptionalBool(get configGetter, key string, errs *[]string) {
	raw := get(key)
	if raw == nil {
		return
	}

	if _, ok := parseStrictBool(raw); !ok {
		appendValidationErrorf(errs, "%s must be a boolean", key)
	}
}

// validateOptionalIntMin validates an optionally configured integer key with a minimum constraint.
// It accepts a getter, the key, a minimum value, and an error collector pointer and appends validation errors.
func validateOptionalIntMin(get configGetter, key string, minVal int, errs *[]string) {
	raw := get(key)
	if raw == nil {
		return
	}

	value, parseErr := parseStrictInt(raw)
	if parseErr != nil {
		appendValidationErrorf(errs, "%s must be an integer", key)
		return
	}

	if value < minVal {
		appendValidationErrorf(errs, "%s must be >= %d", key, minVal)
	}
}

// validateOptionalInt64Min validates an optionally configured int64 key with a minimum constraint.
// It accepts a getter, the key, a minimum value, and an error collector pointer and appends validation errors.
func validateOptionalInt64Min(get configGetter, key string, minVal int64, errs *[]string) {
	raw := get(key)
	if raw == nil {
		return
	}

	value, parseErr := parseStrictInt64(raw)
	if parseErr != nil {
		appendValidationErrorf(errs, "%s must be an integer", key)
		return
	}

	if value < minVal {
		appendValidationErrorf(errs, "%s must be >= %d", key, minVal)
	}
}

// validateOptionalFloatPositive validates an optionally configured positive float key.
// It accepts a getter, the key, and an error collector pointer and appends validation errors.
func validateOptionalFloatPositive(get configGetter, key string, errs *[]string) {
	raw := get(key)
	if raw == nil {
		return
	}

	value, parseErr := parseStrictFloat(raw)
	if parseErr != nil {
		appendValidationErrorf(errs, "%s must be a float", key)
		return
	}

	if value <= 0 {
		appendValidationErrorf(errs, "%s must be > 0", key)
	}
}

// validateOptionalFloatRange validates an optionally configured float key against a numeric range.
// It accepts a getter, range bounds, inclusivity toggles, and an error collector pointer.
func validateOptionalFloatRange(get configGetter, key string, minVal float64, maxVal float64, includeMin bool, includeMax bool, errs *[]string) {
	raw := get(key)
	if raw == nil {
		return
	}

	value, parseErr := parseStrictFloat(raw)
	if parseErr != nil {
		appendValidationErrorf(errs, "%s must be a float", key)
		return
	}

	validMin := value > minVal
	if includeMin {
		validMin = value >= minVal
	}
	validMax := value < maxVal
	if includeMax {
		validMax = value <= maxVal
	}

	if !validMin || !validMax {
		appendValidationErrorf(errs, "%s must be within range", key)
	}
}

// validateOptionalURL validates an optionally configured absolute URL key.
// It accepts a getter, the key, and an error collector pointer and appends validation errors.
func validateOptionalURL(get configGetter, key string, errs *[]string) {
	raw := get(key)
	if raw == nil {
		return
	}

	value, parseErr := parseStrictString(raw)
	if parseErr != nil {
		appendValidationErrorf(errs, "%s must be a string URL", key)
		return
	}

	trimmed := strings.TrimSpace(value)
	if trimmed == "" {
		appendValidationErrorf(errs, "%s must not be empty", key)
		return
	}

	parsed, err := url.Parse(trimmed)
	if err != nil || parsed.Scheme == "" || parsed.Host == "" {
		appendValidationErrorf(errs, "%s must be a valid absolute URL", key)
	}
}

// validateOptionalPathPrefix validates an optionally configured URL base path.
// It accepts a getter, the key, and an error collector pointer and appends validation errors.
func validateOptionalPathPrefix(get configGetter, key string, errs *[]string) {
	raw := get(key)
	if raw == nil {
		return
	}

	value, parseErr := parseStrictString(raw)
	if parseErr != nil {
		appendValidationErrorf(errs, "%s must be a string path", key)
		return
	}

	if !isValidBasePath(value) {
		appendValidationErrorf(errs, "%s must be empty or start with '/'", key)
	}
}

// validateOptionalStringNonEmpty validates an optionally configured non-empty string key.
// It accepts a getter, the key, and an error collector pointer and appends validation errors.
func validateOptionalStringNonEmpty(get configGetter, key string, errs *[]string) {
	raw := get(key)
	if raw == nil {
		return
	}

	value, parseErr := parseStrictString(raw)
	if parseErr != nil {
		appendValidationErrorf(errs, "%s must be a string", key)
		return
	}

	if strings.TrimSpace(value) == "" {
		appendValidationErrorf(errs, "%s must not be empty", key)
	}
}

// validateRequiredStringInMap validates that a required map field is a non-empty string.
// It accepts an error collector pointer, a source map, and the field path label, and appends validation errors.
func validateRequiredStringInMap(errs *[]string, source map[string]any, fieldPath string) {
	parts := strings.Split(fieldPath, ".")
	key := parts[len(parts)-1]
	value, ok := source[key]
	if !ok {
		appendValidationErrorf(errs, "%s is required", fieldPath)
		return
	}

	text, parseErr := parseStrictString(value)
	if parseErr != nil || strings.TrimSpace(text) == "" {
		appendValidationErrorf(errs, "%s must be a non-empty string", fieldPath)
	}
}

// parseStrictBool parses a value as boolean using strict conversion rules.
// It accepts a raw value and returns the parsed boolean and whether parsing succeeded.
func parseStrictBool(value any) (bool, bool) {
	switch v := value.(type) {
	case bool:
		return v, true
	case int:
		return v != 0, true
	case int64:
		return v != 0, true
	case float64:
		if math.Trunc(v) != v {
			return false, false
		}
		return int64(v) != 0, true
	case string:
		trimmed := strings.TrimSpace(v)
		if trimmed == "" {
			return false, false
		}
		switch strings.ToLower(trimmed) {
		case "true", "1", "yes":
			return true, true
		case "false", "0", "no":
			return false, true
		default:
			return false, false
		}
	default:
		return false, false
	}
}

// parseStrictInt parses a value as a strict integer.
// It accepts a raw value and returns the parsed int and an error when parsing fails.
func parseStrictInt(value any) (int, error) {
	switch v := value.(type) {
	case int:
		return v, nil
	case int64:
		return int(v), nil
	case float64:
		if math.Trunc(v) != v {
			return 0, errors.Errorf("%v is not an integer", v)
		}
		return int(v), nil
	case string:
		trimmed := strings.TrimSpace(v)
		if trimmed == "" {
			return 0, errors.New("empty integer string")
		}
		parsed, err := strconv.Atoi(trimmed)
		if err != nil {
			return 0, errors.Wrap(err, "atoi")
		}
		return parsed, nil
	default:
		return 0, errors.Errorf("unsupported int type %T", value)
	}
}

// parseStrictInt64 parses a value as a strict int64.
// It accepts a raw value and returns the parsed int64 and an error when parsing fails.
func parseStrictInt64(value any) (int64, error) {
	parsed, err := parseStrictInt(value)
	if err != nil {
		return 0, errors.WithStack(err)
	}
	return int64(parsed), nil
}

// parseStrictFloat parses a value as a strict floating-point number.
// It accepts a raw value and returns the parsed float64 and an error when parsing fails.
func parseStrictFloat(value any) (float64, error) {
	switch v := value.(type) {
	case float64:
		return v, nil
	case int:
		return float64(v), nil
	case int64:
		return float64(v), nil
	case string:
		trimmed := strings.TrimSpace(v)
		if trimmed == "" {
			return 0, errors.New("empty float string")
		}
		parsed, err := strconv.ParseFloat(trimmed, 64)
		if err != nil {
			return 0, errors.Wrap(err, "parse float")
		}
		return parsed, nil
	default:
		return 0, errors.Errorf("unsupported float type %T", value)
	}
}

// parseStrictString parses a value as a strict string.
// It accepts a raw value and returns the parsed string and an error when parsing fails.
func parseStrictString(value any) (string, error) {
	switch v := value.(type) {
	case string:
		return v, nil
	case []byte:
		return string(v), nil
	default:
		return "", errors.Errorf("unsupported string type %T", value)
	}
}

// isValidBasePath validates a base path used for URL prefixes.
// It accepts a path string and returns whether it is empty or starts with '/'.
func isValidBasePath(path string) bool {
	trimmed := strings.TrimSpace(path)
	if trimmed == "" {
		return true
	}
	return strings.HasPrefix(trimmed, "/")
}

// isValidHost validates a host string without scheme or path components.
// It accepts a host string and returns true when the host is syntactically acceptable.
func isValidHost(host string) bool {
	trimmed := strings.TrimSpace(host)
	if trimmed == "" {
		return false
	}
	if strings.Contains(trimmed, "://") || strings.Contains(trimmed, "/") {
		return false
	}
	return true
}

// appendValidationErrorf appends a formatted validation error to the collector.
// It accepts an error slice pointer, a format string, and format arguments, and has no return value.
func appendValidationErrorf(errs *[]string, format string, args ...any) {
	if errs == nil {
		return
	}
	*errs = append(*errs, fmt.Sprintf(format, args...))
}
