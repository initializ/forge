package runtime

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/initializ/forge/forge-core/types"
)

func TestVaultStartupSnapshotSharedByOverlays(t *testing.T) {
	const key = "FORGE_TEST_STARTUP_VAULT_SECRET"
	t.Setenv(key, "")
	t.Setenv("VAULT_NAMESPACE", "ignored")
	path := filepath.Join(t.TempDir(), "workload-token")
	if err := os.WriteFile(path, []byte("workload-token"), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("INITIALIZ_WORKLOAD_TOKEN_PATH", path)
	var logins, reads atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Vault-Namespace") != "configured" {
			t.Error("expected the configured namespace")
		}
		switch r.URL.Path {
		case "/v1/auth/jwt/login":
			logins.Add(1)
			var body map[string]string
			if json.NewDecoder(r.Body).Decode(&body) != nil || body["jwt"] != "workload-token" {
				t.Error("expected the workload token")
			}
			_, _ = fmt.Fprint(w, `{"auth":{"client_token":"vault-token"}}`)
		case "/v1/secret/data/test":
			reads.Add(1)
			_, _ = fmt.Fprintf(w, `{"data":{"data":{%q:"value"}}}`, key)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	t.Setenv("VAULT_ADDR", server.URL)
	cfg := &types.ForgeConfig{Secrets: types.SecretsConfig{
		Providers: []string{"vault"},
		Vault: &types.VaultSecretsConfig{
			Namespace: "configured", Paths: []string{"test"}, Auth: types.VaultAuthConfig{Role: "agent"},
		},
	}}
	workDir := t.TempDir()
	if err := OverlaySecretsToEnv(cfg, workDir); err != nil {
		t.Fatal(err)
	}
	if os.Getenv(key) != "value" {
		t.Fatal("process environment did not receive Vault secret")
	}
	runner, err := NewRunner(RunnerConfig{Config: cfg, WorkDir: workDir})
	if err != nil {
		t.Fatal(err)
	}
	env := make(map[string]string)
	if err := runner.overlaySecrets(t.Context(), env); err != nil {
		t.Fatal(err)
	}
	if env[key] != "value" || logins.Load() != 1 || reads.Load() != 1 {
		t.Fatalf("expected shared snapshot, got %d logins and %d reads", logins.Load(), reads.Load())
	}
}

func TestVaultStartupFailure(t *testing.T) {
	t.Setenv("VAULT_TOKEN", "test-token")
	for _, tt := range []struct {
		name, provider string
		failOpen       bool
	}{
		{name: "closed", provider: "vault"},
		{name: "open", provider: "vault", failOpen: true},
		{name: "disabled", provider: "env"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var reads atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				reads.Add(1)
				if r.Header.Get("X-Vault-Token") != "test-token" {
					t.Error("expected VAULT_TOKEN")
				}
				w.WriteHeader(http.StatusNotFound)
			}))
			defer server.Close()
			t.Setenv("VAULT_ADDR", "https://unused.example")
			cfg := &types.ForgeConfig{Secrets: types.SecretsConfig{
				Providers: []string{tt.provider},
				Vault: &types.VaultSecretsConfig{
					Address: server.URL, Paths: []string{"missing"}, FailOpen: tt.failOpen,
					Auth: types.VaultAuthConfig{Method: "token"},
				},
			}}
			workDir := t.TempDir()
			runner, err := NewRunner(RunnerConfig{Config: cfg, WorkDir: workDir})
			if err != nil {
				t.Fatal(err)
			}
			for _, err := range []error{OverlaySecretsToEnv(cfg, workDir), runner.overlaySecrets(t.Context(), make(map[string]string))} {
				if tt.name == "closed" {
					if err == nil || !strings.Contains(err.Error(), "HTTP 404") {
						t.Fatalf("expected a Vault error, got %v", err)
					}
				} else if err != nil {
					t.Fatal(err)
				}
			}
			want := int32(1)
			if tt.provider == "env" {
				want = 0
			}
			if reads.Load() != want {
				t.Fatalf("got %d Vault requests, want %d", reads.Load(), want)
			}
		})
	}
}
