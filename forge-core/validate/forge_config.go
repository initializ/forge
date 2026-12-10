package validate

import (
	"fmt"
	"maps"
	"os"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/initializ/forge/forge-core/llm"
	"github.com/initializ/forge/forge-core/scheduler"
	"github.com/initializ/forge/forge-core/secrets"
	"github.com/initializ/forge/forge-core/types"
)

var kebabCasePattern = regexp.MustCompile(`^[a-z0-9]+(-[a-z0-9]+)*$`)

// awsRegionPattern is the shape of an AWS region (e.g. us-east-1,
// eu-west-2, ap-southeast-1). Lowercase letters, digits, and hyphens —
// the same rule the catalog's aws_region field advertises. Used to reject
// a typo'd model.aws_region for provider "bedrock" (#205).
var awsRegionPattern = regexp.MustCompile(`^[a-z0-9-]+$`)

// knownModelAuthSchemes is the accepted set for model.auth_scheme (outbound
// LLM auth). "" / x_api_key resolve to the provider-native header; bearer (#455)
// sends `Authorization: Bearer` (native for openai, replaces x-api-key for
// anthropic); aws_sigv4 (#202) and apikey_header (#302) are the gateway schemes.
var knownModelAuthSchemes = map[string]bool{
	"":                             true,
	"x_api_key":                    true,
	llm.AuthSchemeBearer:           true,
	llm.AuthSchemeAWSSigV4:         true,
	llm.AuthSchemeAPIKeyHeader:     true,
	llm.AuthSchemeAPIKeyHeaderOnly: true,
}

// nativeAuthHeaders are the provider-native auth headers the gateway schemes
// must not overwrite (case-insensitive).
var nativeAuthHeaders = map[string]bool{"authorization": true, "x-api-key": true}

// isGatewayScheme reports whether s sends the key in a gateway header (and so
// honors auth_header_name): apikey_header (additive) or apikey_header_only
// (native suppressed).
func isGatewayScheme(s string) bool {
	return s == llm.AuthSchemeAPIKeyHeader || s == llm.AuthSchemeAPIKeyHeaderOnly
}

var (
	agentIDPattern = regexp.MustCompile(`^[a-z0-9-]+$`)
	semverPattern  = regexp.MustCompile(`^(0|[1-9]\d*)\.(0|[1-9]\d*)\.(0|[1-9]\d*)(?:-((?:0|[1-9]\d*|\d*[a-zA-Z-][0-9a-zA-Z-]*)(?:\.(?:0|[1-9]\d*|\d*[a-zA-Z-][0-9a-zA-Z-]*))*))?(?:\+([0-9a-zA-Z-]+(?:\.[0-9a-zA-Z-]+)*))?$`)

	knownFrameworks      = map[string]bool{"forge": true, "crewai": true, "langchain": true, "custom": true}
	knownEgressProfiles  = map[string]bool{"strict": true, "standard": true, "permissive": true}
	knownEgressModes     = map[string]bool{"deny-all": true, "allowlist": true, "dev-open": true}
	knownSecretProviders = map[string]bool{"env": true, "encrypted-file": true, "vault": true}
	knownGuardrailTypes  = map[string]bool{
		"no_pii":                   true,
		"jailbreak_protection":     true,
		"tool_scope_enforcement":   true,
		"output_format_validation": true,
		"content_filter":           true,
	}
)

// ValidationResult holds errors and warnings from config validation.
type ValidationResult struct {
	Errors   []string
	Warnings []string
}

// IsValid returns true if there are no validation errors.
func (r *ValidationResult) IsValid() bool {
	return len(r.Errors) == 0
}

// ValidateForgeConfig checks a ForgeConfig for errors and warnings.
func ValidateForgeConfig(cfg *types.ForgeConfig) *ValidationResult {
	r := &ValidationResult{}

	if cfg.AgentID == "" {
		r.Errors = append(r.Errors, "agent_id is required")
	} else if !agentIDPattern.MatchString(cfg.AgentID) {
		r.Errors = append(r.Errors, fmt.Sprintf("agent_id %q must match ^[a-z0-9-]+$", cfg.AgentID))
	}

	if cfg.Version == "" {
		r.Errors = append(r.Errors, "version is required")
	} else if !semverPattern.MatchString(cfg.Version) {
		r.Errors = append(r.Errors, fmt.Sprintf("version %q is not valid semver", cfg.Version))
	}

	if cfg.Entrypoint == "" && cfg.Framework != "forge" {
		r.Errors = append(r.Errors, "entrypoint is required")
	}

	for i, t := range cfg.Tools {
		if t.Name == "" {
			r.Errors = append(r.Errors, fmt.Sprintf("tools[%d]: name is required", i))
		}
	}

	for i, fb := range cfg.Model.Fallbacks {
		if fb.MaxTokens < 0 {
			r.Errors = append(r.Errors, fmt.Sprintf("model.fallbacks[%d].max_tokens must be non-negative", i))
		}
	}

	if _, valid := types.ParseTracingMessageFormat(cfg.Observability.Tracing.MessageFormat); !valid {
		r.Errors = append(r.Errors, "observability.tracing.message_format must be forge or otel")
	}

	if cfg.Model.MaxTokens < 0 {
		r.Errors = append(r.Errors, "model.max_tokens must be non-negative")
	}

	if cfg.Model.Provider != "" && cfg.Model.Name == "" {
		r.Warnings = append(r.Warnings, "model.provider is set but model.name is empty")
	}

	if cfg.Model.OrganizationID != "" && cfg.Model.Provider != "" &&
		cfg.Model.Provider != "openai" && cfg.Model.Provider != llm.ProviderOpenAIResponses {
		r.Warnings = append(r.Warnings, fmt.Sprintf("model.organization_id is set but provider is %q (only used by openai / openai-responses)", cfg.Model.Provider))
	}

	// Native Bedrock (provider: bedrock, #205) signs every request with
	// SigV4 for a region-scoped endpoint, so the region is required — it
	// drives both the default host (bedrock-runtime.<region>.amazonaws.com)
	// and the signature scope. auth_scheme is not needed (signing is
	// intrinsic); warn if it's set since the bedrock client ignores it.
	if cfg.Model.Provider == llm.ProviderBedrock {
		if cfg.Model.AWSRegion == "" {
			r.Errors = append(r.Errors, "model.aws_region is required for provider \"bedrock\" (drives the endpoint host and SigV4 signature scope)")
		} else if !awsRegionPattern.MatchString(cfg.Model.AWSRegion) {
			// A malformed region silently produces a bad host AND poisons the
			// region-derived egress allowlist entry, so reject it up front.
			r.Errors = append(r.Errors, fmt.Sprintf("model.aws_region %q is not a valid region (expected e.g. us-east-1)", cfg.Model.AWSRegion))
		}
		// model.name is only a warning in general, but for bedrock it is the
		// URL path segment (/model/<name>/converse) — empty yields "/model//converse".
		if cfg.Model.Name == "" {
			r.Errors = append(r.Errors, "model.name is required for provider \"bedrock\" (it is the /model/<id>/converse path segment)")
		}
		if cfg.Model.AuthScheme != "" {
			r.Warnings = append(r.Warnings, "model.auth_scheme is ignored for provider \"bedrock\"; SigV4 signing is intrinsic")
		}
	}

	// model.auth_scheme validation (#202 / #302). An unrecognized value
	// silently degrades to native-headers-only — reproducing the exact 401
	// the apikey_header scheme exists to fix — so reject it here.
	if s := cfg.Model.AuthScheme; !knownModelAuthSchemes[s] {
		r.Errors = append(r.Errors, fmt.Sprintf("model.auth_scheme %q is not recognized (known: x_api_key, bearer, aws_sigv4, apikey_header, apikey_header_only)", s))
	}
	// Only the openai, openai-responses, and anthropic clients honor
	// auth_scheme; warn if it's set on a provider that will silently ignore it.
	if s := cfg.Model.AuthScheme; (s == llm.AuthSchemeAWSSigV4 || s == llm.AuthSchemeAPIKeyHeader || s == llm.AuthSchemeAPIKeyHeaderOnly || s == llm.AuthSchemeBearer) &&
		cfg.Model.Provider != "" && cfg.Model.Provider != "openai" &&
		cfg.Model.Provider != llm.ProviderOpenAIResponses && cfg.Model.Provider != "anthropic" {
		r.Warnings = append(r.Warnings, fmt.Sprintf("model.auth_scheme %q only affects the openai, openai-responses, and anthropic clients; provider %q ignores it", s, cfg.Model.Provider))
	}
	// The gateway header must not collide with a native auth header, or it
	// would overwrite the provider's Bearer / x-api-key with the raw key —
	// breaking auth in a maximally confusing way (#303 review). Applies to
	// both gateway schemes.
	if isGatewayScheme(cfg.Model.AuthScheme) && cfg.Model.AuthHeaderName != "" &&
		nativeAuthHeaders[strings.ToLower(cfg.Model.AuthHeaderName)] {
		r.Errors = append(r.Errors, fmt.Sprintf("model.auth_header_name %q collides with a native auth header; choose a distinct gateway header (e.g. apikey, x-gateway-key)", cfg.Model.AuthHeaderName))
	}
	// auth_header_name only applies to the gateway schemes.
	if cfg.Model.AuthHeaderName != "" && !isGatewayScheme(cfg.Model.AuthScheme) {
		r.Warnings = append(r.Warnings, `model.auth_header_name is set but auth_scheme is not "apikey_header" / "apikey_header_only"; it will be ignored`)
	}
	// disable_store only affects the openai-responses client (store=false on
	// the Responses API); warn if it's set where it will be ignored (#383).
	if cfg.Model.DisableStore && cfg.Model.Provider != "" && cfg.Model.Provider != llm.ProviderOpenAIResponses {
		r.Warnings = append(r.Warnings, fmt.Sprintf("model.disable_store only affects the openai-responses provider; provider %q ignores it", cfg.Model.Provider))
	}

	if cfg.Framework != "" && !knownFrameworks[cfg.Framework] {
		r.Warnings = append(r.Warnings, fmt.Sprintf("unknown framework %q (known: forge, crewai, langchain)", cfg.Framework))
	}

	// Validate egress config
	if cfg.Egress.Profile != "" && !knownEgressProfiles[cfg.Egress.Profile] {
		r.Errors = append(r.Errors, fmt.Sprintf("egress.profile %q must be one of: strict, standard, permissive", cfg.Egress.Profile))
	}
	if cfg.Egress.Mode != "" && !knownEgressModes[cfg.Egress.Mode] {
		r.Errors = append(r.Errors, fmt.Sprintf("egress.mode %q must be one of: deny-all, allowlist, dev-open", cfg.Egress.Mode))
	}
	if cfg.Egress.Mode == "dev-open" {
		r.Warnings = append(r.Warnings, "egress mode 'dev-open' is not recommended for production")
	}

	// Validate secrets config
	for _, p := range cfg.Secrets.Providers {
		if !knownSecretProviders[p] {
			r.Warnings = append(r.Warnings, fmt.Sprintf("unknown secret provider %q (known: env, encrypted-file, vault)", p))
		}
	}

	validateVaultSecrets(cfg.Secrets, r)

	// Validate schedules config
	seenScheduleIDs := make(map[string]bool, len(cfg.Schedules))
	for i, s := range cfg.Schedules {
		if s.ID == "" {
			r.Errors = append(r.Errors, fmt.Sprintf("schedules[%d]: id is required", i))
		} else if !kebabCasePattern.MatchString(s.ID) {
			r.Errors = append(r.Errors, fmt.Sprintf("schedules[%d]: id %q must be kebab-case", i, s.ID))
		} else if seenScheduleIDs[s.ID] {
			r.Errors = append(r.Errors, fmt.Sprintf("schedules[%d]: duplicate id %q", i, s.ID))
		} else {
			seenScheduleIDs[s.ID] = true
		}

		if s.Cron == "" {
			r.Errors = append(r.Errors, fmt.Sprintf("schedules[%d]: cron is required", i))
		} else if _, err := scheduler.Parse(s.Cron); err != nil {
			r.Errors = append(r.Errors, fmt.Sprintf("schedules[%d]: invalid cron %q: %s", i, s.Cron, err))
		}

		if s.Task == "" {
			r.Errors = append(r.Errors, fmt.Sprintf("schedules[%d]: task is required", i))
		}
	}

	ValidateAuthConfig(cfg.Auth, r)
	ValidateMCPConfig(cfg.MCP, r)
	validateStandaloneDelegatedConsent(cfg, r)

	return r
}

// validateStandaloneDelegatedConsent enforces the standalone (#332) rules for
// auth.type=user servers that have NO platform block: without a platform token
// endpoint, Forge runs the per-user OAuth itself, which needs explicit
// endpoints + client_id (no runtime discovery) and the authorization_code
// grant. Lives here (not in ValidateMCPConfig) because the standalone-vs-managed
// distinction depends on the top-level platform block. Mirrors NewServer.
func validateStandaloneDelegatedConsent(cfg *types.ForgeConfig, r *ValidationResult) {
	managed := cfg.Platform != nil && cfg.Platform.TokenEndpoint != ""
	if managed {
		return
	}
	for i, s := range cfg.MCP.Servers {
		if s.Auth == nil || s.Auth.Type != "user" {
			continue
		}
		prefix := fmt.Sprintf("mcp.servers[%d] (%s)", i, s.Name)
		if s.Auth.Grant != "" && s.Auth.Grant != "authorization_code" {
			r.Errors = append(r.Errors, prefix+": standalone auth.type=user (no platform block) uses the authorization_code grant — remove grant or set it to authorization_code")
		}
		if s.Auth.AuthorizeURL == "" || s.Auth.TokenURL == "" || s.Auth.ClientID == "" {
			r.Errors = append(r.Errors, prefix+": standalone auth.type=user requires explicit auth.authorize_url, auth.token_url, and auth.client_id (no runtime discovery) — or add a platform block for managed delegation")
		}
	}
}

func validateVaultSecrets(cfg types.SecretsConfig, r *ValidationResult) {
	vault := cfg.Vault
	if !slices.Contains(cfg.Providers, "vault") {
		if vault != nil {
			r.Warnings = append(r.Warnings, "secrets.vault is ignored unless vault is listed in secrets.providers")
		}
		return
	}
	if vault == nil {
		r.Errors = append(r.Errors, "secrets.providers lists vault without a secrets.vault block")
		return
	}
	if len(vault.Paths) == 0 {
		r.Errors = append(r.Errors, "secrets.vault.paths requires at least one path")
	}
	for i, path := range vault.Paths {
		if !secrets.ValidVaultPath(path) {
			r.Errors = append(r.Errors, fmt.Sprintf("secrets.vault.paths[%d] must be relative to the mount, without '..' or a leading 'data/'", i))
		}
	}
	address := vault.Address
	if address == "" {
		address = os.Getenv("VAULT_ADDR")
	}
	if address == "" {
		r.Warnings = append(r.Warnings, "secrets.vault.address is empty and VAULT_ADDR is unset")
	} else if !secrets.ValidVaultAddress(address) {
		r.Errors = append(r.Errors, "secrets.vault.address must use HTTPS or loopback HTTP")
	}
	switch vault.Auth.Method {
	case "", "jwt":
		if vault.Auth.Role == "" {
			r.Errors = append(r.Errors, "secrets.vault.auth.role is required for jwt authentication")
		}
	case "token":
	default:
		r.Errors = append(r.Errors, "secrets.vault.auth.method must be jwt or token")
	}
	if vault.Auth.TokenFile != "" && vault.Auth.TokenEnv != "" {
		r.Errors = append(r.Errors, "secrets.vault.auth.token_file and token_env are mutually exclusive")
	}
	if vault.Timeout < 0 || vault.Timeout > time.Minute {
		r.Errors = append(r.Errors, "secrets.vault.timeout must be between 0 and 60s")
	}
	for _, key := range slices.Sorted(maps.Keys(vault.Keys)) {
		if !secrets.ValidSecretEnvKey(key) {
			r.Errors = append(r.Errors, fmt.Sprintf("secrets.vault.keys entry %q must be a valid environment variable name", key))
		}
	}
}
