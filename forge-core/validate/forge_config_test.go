package validate

import (
	"strings"
	"testing"

	"github.com/initializ/forge/forge-core/types"
)

func validConfig() *types.ForgeConfig {
	return &types.ForgeConfig{
		AgentID:    "my-agent",
		Version:    "0.1.0",
		Framework:  "langchain",
		Entrypoint: "python agent.py",
		Model: types.ModelRef{
			Provider: "openai",
			Name:     "gpt-4",
		},
		Tools: []types.ToolRef{
			{Name: "web-search", Type: "builtin"},
		},
	}
}

func TestValidateForgeConfig_Valid(t *testing.T) {
	r := ValidateForgeConfig(validConfig())
	if !r.IsValid() {
		t.Fatalf("expected valid, got errors: %v", r.Errors)
	}
	if len(r.Warnings) != 0 {
		t.Fatalf("expected no warnings, got: %v", r.Warnings)
	}
}

func hasSubstr(ss []string, sub string) bool {
	for _, s := range ss {
		if strings.Contains(s, sub) {
			return true
		}
	}
	return false
}

// TestValidateForgeConfig_AuthScheme covers the #303-review validation:
// unknown scheme → error; apikey_header is accepted; a custom header
// colliding with a native auth header → error; auth_scheme on an
// unsupported provider and a stray auth_header_name → warnings.
func TestValidateForgeConfig_AuthScheme(t *testing.T) {
	t.Run("apikey_header is valid", func(t *testing.T) {
		cfg := validConfig()
		cfg.Model.AuthScheme = "apikey_header"
		cfg.Model.AuthHeaderName = "x-gateway-key"
		r := ValidateForgeConfig(cfg)
		if !r.IsValid() {
			t.Fatalf("expected valid, got errors: %v", r.Errors)
		}
	})

	t.Run("apikey_header_only is valid and honors auth_header_name", func(t *testing.T) {
		cfg := validConfig()
		cfg.Model.AuthScheme = "apikey_header_only"
		cfg.Model.AuthHeaderName = "x-gateway-key"
		r := ValidateForgeConfig(cfg)
		if !r.IsValid() {
			t.Fatalf("expected valid, got errors: %v", r.Errors)
		}
		if hasSubstr(r.Warnings, "auth_header_name is set but auth_scheme") {
			t.Errorf("auth_header_name must apply to apikey_header_only, got warnings=%v", r.Warnings)
		}
	})

	t.Run("apikey_header_only header collision errors", func(t *testing.T) {
		cfg := validConfig()
		cfg.Model.AuthScheme = "apikey_header_only"
		cfg.Model.AuthHeaderName = "x-api-key" // collides with native
		r := ValidateForgeConfig(cfg)
		if r.IsValid() || !hasSubstr(r.Errors, "collides with a native auth header") {
			t.Fatalf("expected a collision error, got errors=%v", r.Errors)
		}
	})

	t.Run("unknown scheme errors", func(t *testing.T) {
		cfg := validConfig()
		cfg.Model.AuthScheme = "apikey_headr" // typo
		r := ValidateForgeConfig(cfg)
		if r.IsValid() || !hasSubstr(r.Errors, "auth_scheme") {
			t.Fatalf("expected an auth_scheme error, got errors=%v", r.Errors)
		}
	})

	t.Run("header collision errors", func(t *testing.T) {
		cfg := validConfig()
		cfg.Model.AuthScheme = "apikey_header"
		cfg.Model.AuthHeaderName = "Authorization" // case-insensitive collision
		r := ValidateForgeConfig(cfg)
		if r.IsValid() || !hasSubstr(r.Errors, "collides with a native auth header") {
			t.Fatalf("expected a collision error, got errors=%v", r.Errors)
		}
	})

	t.Run("scheme on unsupported provider warns", func(t *testing.T) {
		cfg := validConfig()
		cfg.Model.Provider = "gemini"
		cfg.Model.AuthScheme = "apikey_header"
		r := ValidateForgeConfig(cfg)
		if !r.IsValid() || !hasSubstr(r.Warnings, "only affects the openai, openai-responses, and anthropic clients") {
			t.Fatalf("expected a provider warning and no error; errors=%v warnings=%v", r.Errors, r.Warnings)
		}
	})

	t.Run("scheme on openai-responses does not warn", func(t *testing.T) {
		cfg := validConfig()
		cfg.Model.Provider = "openai-responses"
		cfg.Model.AuthScheme = "apikey_header"
		r := ValidateForgeConfig(cfg)
		if !r.IsValid() || hasSubstr(r.Warnings, "ignores it") {
			t.Fatalf("openai-responses honors auth_scheme; expected no ignore-warning; errors=%v warnings=%v", r.Errors, r.Warnings)
		}
	})

	t.Run("disable_store on wrong provider warns", func(t *testing.T) {
		cfg := validConfig()
		cfg.Model.Provider = "openai"
		cfg.Model.DisableStore = true
		r := ValidateForgeConfig(cfg)
		if !r.IsValid() || !hasSubstr(r.Warnings, "disable_store only affects the openai-responses provider") {
			t.Fatalf("expected disable_store warning; errors=%v warnings=%v", r.Errors, r.Warnings)
		}
	})

	t.Run("disable_store on openai-responses does not warn", func(t *testing.T) {
		cfg := validConfig()
		cfg.Model.Provider = "openai-responses"
		cfg.Model.DisableStore = true
		r := ValidateForgeConfig(cfg)
		if !r.IsValid() || hasSubstr(r.Warnings, "disable_store only affects") {
			t.Fatalf("openai-responses honors disable_store; expected no warning; errors=%v warnings=%v", r.Errors, r.Warnings)
		}
	})

	t.Run("stray auth_header_name warns", func(t *testing.T) {
		cfg := validConfig()
		cfg.Model.AuthHeaderName = "apikey" // no apikey_header scheme
		r := ValidateForgeConfig(cfg)
		if !r.IsValid() || !hasSubstr(r.Warnings, "auth_header_name is set but auth_scheme") {
			t.Fatalf("expected a stray-header warning and no error; errors=%v warnings=%v", r.Errors, r.Warnings)
		}
	})
}

func TestValidateForgeConfig_InvalidAgentID(t *testing.T) {
	cfg := validConfig()
	cfg.AgentID = "My_Agent!"
	r := ValidateForgeConfig(cfg)
	if r.IsValid() {
		t.Fatal("expected invalid")
	}
	if len(r.Errors) != 1 {
		t.Fatalf("expected 1 error, got %d: %v", len(r.Errors), r.Errors)
	}
}

func TestValidateForgeConfig_EmptyAgentID(t *testing.T) {
	cfg := validConfig()
	cfg.AgentID = ""
	r := ValidateForgeConfig(cfg)
	if r.IsValid() {
		t.Fatal("expected invalid")
	}
}

func TestValidateForgeConfig_BadSemver(t *testing.T) {
	cfg := validConfig()
	cfg.Version = "v1.0"
	r := ValidateForgeConfig(cfg)
	if r.IsValid() {
		t.Fatal("expected invalid")
	}
}

func TestValidateForgeConfig_EmptyEntrypoint(t *testing.T) {
	cfg := validConfig()
	cfg.Entrypoint = ""
	r := ValidateForgeConfig(cfg)
	if r.IsValid() {
		t.Fatal("expected invalid")
	}
}

func TestValidateForgeConfig_EmptyToolName(t *testing.T) {
	cfg := validConfig()
	cfg.Tools = []types.ToolRef{{Name: ""}}
	r := ValidateForgeConfig(cfg)
	if r.IsValid() {
		t.Fatal("expected invalid")
	}
}

func TestValidateForgeConfig_ProviderWithoutName(t *testing.T) {
	cfg := validConfig()
	cfg.Model = types.ModelRef{Provider: "openai", Name: ""}
	r := ValidateForgeConfig(cfg)
	if !r.IsValid() {
		t.Fatalf("expected valid, got errors: %v", r.Errors)
	}
	if len(r.Warnings) != 1 {
		t.Fatalf("expected 1 warning, got %d: %v", len(r.Warnings), r.Warnings)
	}
}

func TestValidateForgeConfig_UnknownFramework(t *testing.T) {
	cfg := validConfig()
	cfg.Framework = "autogen"
	r := ValidateForgeConfig(cfg)
	if !r.IsValid() {
		t.Fatalf("expected valid, got errors: %v", r.Errors)
	}
	if len(r.Warnings) != 1 {
		t.Fatalf("expected 1 warning, got %d: %v", len(r.Warnings), r.Warnings)
	}
}

func TestValidateForgeConfig_OrgIDOnNonOpenAI(t *testing.T) {
	cfg := validConfig()
	cfg.Model.Provider = "anthropic"
	cfg.Model.OrganizationID = "org-test-123"
	r := ValidateForgeConfig(cfg)
	if !r.IsValid() {
		t.Fatalf("expected valid, got errors: %v", r.Errors)
	}
	found := false
	for _, w := range r.Warnings {
		if len(w) > 0 && w[0:5] == "model" {
			found = true
		}
	}
	if !found {
		t.Error("expected warning about organization_id on non-openai provider")
	}
}

func TestValidateForgeConfig_OrgIDOnOpenAI(t *testing.T) {
	cfg := validConfig()
	cfg.Model.Provider = "openai"
	cfg.Model.OrganizationID = "org-test-123"
	r := ValidateForgeConfig(cfg)
	if !r.IsValid() {
		t.Fatalf("expected valid, got errors: %v", r.Errors)
	}
	// Should NOT produce a warning for openai
	for _, w := range r.Warnings {
		if len(w) > 18 && w[:18] == "model.organization" {
			t.Errorf("unexpected warning for openai: %s", w)
		}
	}
}

// TestValidateForgeConfig_Bedrock covers #205: provider "bedrock"
// requires aws_region (drives host + SigV4 scope) and treats
// auth_scheme as redundant (warning).
func TestValidateForgeConfig_Bedrock(t *testing.T) {
	t.Run("region present is valid", func(t *testing.T) {
		cfg := validConfig()
		cfg.Model.Provider = "bedrock"
		cfg.Model.Name = "anthropic.claude-sonnet-4-20250514-v1:0"
		cfg.Model.AWSRegion = "us-east-1"
		r := ValidateForgeConfig(cfg)
		if !r.IsValid() {
			t.Fatalf("expected valid, got errors: %v", r.Errors)
		}
	})

	t.Run("missing region is an error", func(t *testing.T) {
		cfg := validConfig()
		cfg.Model.Provider = "bedrock"
		cfg.Model.Name = "anthropic.claude-sonnet-4-20250514-v1:0"
		r := ValidateForgeConfig(cfg)
		if r.IsValid() || !hasSubstr(r.Errors, "aws_region is required") {
			t.Fatalf("expected an aws_region error, got errors=%v", r.Errors)
		}
	})

	t.Run("malformed region is an error", func(t *testing.T) {
		cfg := validConfig()
		cfg.Model.Provider = "bedrock"
		cfg.Model.Name = "us.anthropic.claude-sonnet-4-20250514-v1:0"
		cfg.Model.AWSRegion = "us-east-1x!"
		r := ValidateForgeConfig(cfg)
		if r.IsValid() || !hasSubstr(r.Errors, "is not a valid region") {
			t.Fatalf("expected a region-format error, got errors=%v", r.Errors)
		}
	})

	t.Run("empty name is a bedrock error", func(t *testing.T) {
		cfg := validConfig()
		cfg.Model.Provider = "bedrock"
		cfg.Model.Name = ""
		cfg.Model.AWSRegion = "us-east-1"
		r := ValidateForgeConfig(cfg)
		if r.IsValid() || !hasSubstr(r.Errors, `model.name is required for provider "bedrock"`) {
			t.Fatalf("expected a bedrock model.name error, got errors=%v", r.Errors)
		}
	})

	t.Run("auth_scheme warns as redundant", func(t *testing.T) {
		cfg := validConfig()
		cfg.Model.Provider = "bedrock"
		cfg.Model.Name = "anthropic.claude-sonnet-4-20250514-v1:0"
		cfg.Model.AWSRegion = "us-east-1"
		cfg.Model.AuthScheme = "aws_sigv4"
		r := ValidateForgeConfig(cfg)
		if !hasSubstr(r.Warnings, "auth_scheme is ignored for provider") {
			t.Fatalf("expected a redundant-auth_scheme warning, got warnings=%v", r.Warnings)
		}
	})
}

func TestValidateForgeConfig_MaxTokens(t *testing.T) {
	for _, tc := range []struct {
		name      string
		maxTokens int
		wantErr   bool
	}{
		{"negative", -1, true},
		{"default", 0, false},
		{"configured", 16000, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := validConfig()
			cfg.Model.MaxTokens = tc.maxTokens
			r := ValidateForgeConfig(cfg)
			if !r.IsValid() != tc.wantErr || hasSubstr(r.Errors, "model.max_tokens") != tc.wantErr {
				t.Fatalf("want max_tokens error=%v, got errors=%v", tc.wantErr, r.Errors)
			}
		})
	}
}

func TestValidateForgeConfig_FallbackMaxTokens(t *testing.T) {
	for _, limit := range []int{-1, 0, 2000} {
		cfg := validConfig()
		cfg.Model.Fallbacks = []types.ModelFallback{{Provider: "ollama", MaxTokens: limit}}
		r := ValidateForgeConfig(cfg)
		if hasSubstr(r.Errors, "model.fallbacks[0].max_tokens") != (limit < 0) {
			t.Fatalf("limit=%d: errors=%v", limit, r.Errors)
		}
	}
}

func TestValidateForgeConfig_TracingMessageFormat(t *testing.T) {
	for _, format := range []string{"", "forge", "otel", "OtEl", "other"} {
		cfg := validConfig()
		cfg.Observability.Tracing.MessageFormat = format
		result := ValidateForgeConfig(cfg)
		if hasSubstr(result.Errors, "observability.tracing.message_format") != (format == "other") {
			t.Errorf("format %q: validation errors = %v", format, result.Errors)
		}
	}
}
