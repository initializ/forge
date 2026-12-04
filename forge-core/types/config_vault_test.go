package types

import (
	"reflect"
	"testing"
	"time"
)

func TestParseVaultSecrets(t *testing.T) {
	t.Setenv("TEST_VAULT_HOST", "vault.example.com")
	t.Setenv("TEST_VAULT_NAMESPACE", "engineering")
	t.Setenv("TEST_VAULT_AGENT", "ops")
	cfg, err := ParseForgeConfig([]byte(`
agent_id: ops
version: 1.0.0
framework: forge
secrets:
  providers: [vault, env]
  vault:
    address: https://${TEST_VAULT_HOST}
    namespace: ${TEST_VAULT_NAMESPACE}
    mount: internal
    paths: ["agents/${TEST_VAULT_AGENT}", common]
    key_prefix: FORGE_
    keys:
      API_KEY: api
    timeout: 12s
    fail_open: true
    auth:
      method: jwt
      mount: workload
      role: ops
      token_file: /run/token
      token_env: TOKEN_NAME
`))
	if err != nil {
		t.Fatal(err)
	}
	want := SecretsConfig{
		Providers: []string{"vault", "env"},
		Vault: &VaultSecretsConfig{
			Address: "https://vault.example.com", Namespace: "engineering", Mount: "internal",
			Paths: []string{"agents/ops", "common"}, KeyPrefix: "FORGE_", Keys: map[string]string{"API_KEY": "api"},
			Timeout: 12 * time.Second, FailOpen: true,
			Auth: VaultAuthConfig{Method: "jwt", Mount: "workload", Role: "ops", TokenFile: "/run/token", TokenEnv: "TOKEN_NAME"},
		},
	}
	if !reflect.DeepEqual(cfg.Secrets, want) {
		t.Fatalf("parsed Vault config = %+v", cfg.Secrets.Vault)
	}
}
