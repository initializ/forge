package validate

import (
	"strings"
	"testing"
	"time"

	"github.com/initializ/forge/forge-core/types"
)

func TestValidateVaultSecrets(t *testing.T) {
	for _, tt := range []struct {
		name    string
		change  func(*types.SecretsConfig)
		envAddr string
		want    string
		warn    bool
	}{
		{name: "default jwt"},
		{name: "token", change: func(c *types.SecretsConfig) { c.Vault.Auth = types.VaultAuthConfig{Method: "token"} }},
		{name: "loopback", change: func(c *types.SecretsConfig) { c.Vault.Address = "http://[::1]:8200" }},
		{name: "missing block", change: func(c *types.SecretsConfig) { c.Vault = nil }, want: "without a secrets.vault block"},
		{name: "disabled", change: func(c *types.SecretsConfig) { c.Providers = []string{"env"}; c.Vault = &types.VaultSecretsConfig{} }, want: "is ignored", warn: true},
		{name: "no paths", change: func(c *types.SecretsConfig) { c.Vault.Paths = nil }, want: "at least one path"},
		{name: "empty path", change: vaultPath(""), want: "relative to the mount"},
		{name: "dot dot", change: vaultPath("agent/../key"), want: "relative to the mount"},
		{name: "absolute", change: vaultPath("/agent/key"), want: "relative to the mount"},
		{name: "api style", change: vaultPath("data/agent/key"), want: "relative to the mount"},
		{name: "non-loopback http", change: func(c *types.SecretsConfig) { c.Vault.Address = "http://vault.example.com" }, want: "HTTPS or loopback HTTP"},
		{name: "missing address", change: func(c *types.SecretsConfig) { c.Vault.Address = "" }, want: "VAULT_ADDR is unset", warn: true},
		{name: "address fallback", change: func(c *types.SecretsConfig) { c.Vault.Address = "" }, envAddr: "https://vault.example.com"},
		{name: "invalid address fallback", change: func(c *types.SecretsConfig) { c.Vault.Address = "" }, envAddr: "http://vault.example.com", want: "HTTPS or loopback HTTP"},
		{name: "invalid auth method", change: func(c *types.SecretsConfig) { c.Vault.Auth.Method = "oidc" }, want: "must be jwt or token"},
		{name: "missing jwt role", change: func(c *types.SecretsConfig) { c.Vault.Auth.Role = "" }, want: "auth.role is required"},
		{name: "multiple sources", change: func(c *types.SecretsConfig) { c.Vault.Auth.TokenFile, c.Vault.Auth.TokenEnv = "/run/token", "JWT" }, want: "mutually exclusive"},
		{name: "negative timeout", change: func(c *types.SecretsConfig) { c.Vault.Timeout = -time.Second }, want: "between 0 and 60s"},
		{name: "excessive timeout", change: func(c *types.SecretsConfig) { c.Vault.Timeout = time.Minute + time.Millisecond }, want: "between 0 and 60s"},
		{name: "invalid key", change: func(c *types.SecretsConfig) { c.Vault.Keys = map[string]string{"BAD-KEY": "value"} }, want: "valid environment variable name"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("VAULT_ADDR", tt.envAddr)
			cfg := &types.ForgeConfig{
				AgentID: "agent", Version: "1.0.0", Framework: "forge",
				Secrets: types.SecretsConfig{
					Providers: []string{"vault"},
					Vault: &types.VaultSecretsConfig{
						Address: "https://vault.example.com", Paths: []string{"agent/key"},
						Auth: types.VaultAuthConfig{Role: "agent"},
					},
				},
			}
			if tt.change != nil {
				tt.change(&cfg.Secrets)
			}
			result := ValidateForgeConfig(cfg)
			if tt.want == "" {
				if len(result.Errors) != 0 || len(result.Warnings) != 0 {
					t.Fatalf("unexpected errors or warnings: %+v", result)
				}
				return
			}
			issues := result.Errors
			if tt.warn {
				if !result.IsValid() {
					t.Fatalf("warning must not invalidate config: %+v", result)
				}
				issues = result.Warnings
			}
			if len(issues) != 1 || !strings.Contains(issues[0], tt.want) {
				t.Fatalf("expected %q, got %+v", tt.want, result)
			}
		})
	}
}

func vaultPath(path string) func(*types.SecretsConfig) {
	return func(c *types.SecretsConfig) { c.Vault.Paths = []string{path} }
}
