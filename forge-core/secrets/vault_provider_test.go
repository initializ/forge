package secrets

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/initializ/forge/forge-core/identity"
)

func TestVaultSnapshot(t *testing.T) {
	for _, namespace := range []string{"", "team"} {
		for _, method := range []string{"jwt", "token"} {
			t.Run(method+"/"+namespace, func(t *testing.T) {
				var logins atomic.Int32
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.Header.Get("X-Vault-Namespace") != namespace || (namespace == "" && len(r.Header.Values("X-Vault-Namespace")) != 0) {
						t.Error("unexpected namespace header")
					}
					token := "source-token"
					if method == "jwt" {
						token = "vault-token"
					}
					switch r.URL.Path {
					case "/v1/auth/custom/login":
						logins.Add(1)
						var body map[string]string
						if r.Method != http.MethodPost || json.NewDecoder(r.Body).Decode(&body) != nil || body["role"] != "forge" || body["jwt"] != "source-token" {
							t.Error("unexpected login request")
						}
						_, _ = fmt.Fprint(w, `{"auth":{"client_token":"vault-token"}}`)
					case "/v1/kv/data/agents/first", "/v1/kv/data/second":
						if r.Method != http.MethodGet || r.Header.Get("X-Vault-Token") != token {
							t.Error("unexpected read request")
						}
						if strings.HasSuffix(r.URL.Path, "/first") {
							_, _ = fmt.Fprint(w, `{"data":{"data":{"FORGE_SHARED":"first","FORGE_NUMBER":9007199254740993,"FORGE_BOOL":true,"FORGE_OBJ":{},"FORGE_ARRAY":[],"FORGE_BAD-NAME":"bad","FORGE_2BAD":"bad","FORGE_ALIAS":"collision","FORGE_MAPPED":"mapped","custom.field":"explicit","IGNORED":"ignored"}}}`)
						} else {
							_, _ = fmt.Fprint(w, `{"data":{"data":{"FORGE_SHARED":"second","FORGE_EXTRA":"extra"}}}`)
						}
					default:
						t.Errorf("unexpected path %s", r.URL.Path)
						http.NotFound(w, r)
					}
				}))
				defer server.Close()
				t.Setenv("FORGE_TEST_VAULT_TOKEN", "source-token")
				provider := newTestVault(t, VaultOptions{
					Address: server.URL, Namespace: namespace, Mount: "kv", Paths: []string{"agents/first", "second"},
					AuthMethod: method, AuthMount: "custom", Role: "forge", KeyPrefix: "FORGE_",
					Keys: map[string]string{"ALIAS": "custom.field", "RENAMED": "FORGE_MAPPED"},
				})
				if _, err := provider.Get("SHARED"); err == nil || IsNotFound(err) {
					t.Fatal("expected a load error before Load")
				}
				if err := provider.Load(t.Context()); err != nil {
					t.Fatal(err)
				}
				wantLogins := int32(0)
				if method == "jwt" {
					wantLogins = 1
				}
				if got := logins.Load(); got != wantLogins {
					t.Fatalf("logins = %d, want %d", got, wantLogins)
				}
				if provider.Name() != "vault" {
					t.Fatalf("Name() = %q", provider.Name())
				}
				keys, err := provider.List()
				if err != nil || !reflect.DeepEqual(keys, []string{"ALIAS", "BOOL", "EXTRA", "NUMBER", "RENAMED", "SHARED"}) {
					t.Fatalf("List() = %v, %v", keys, err)
				}
				for key, want := range map[string]string{"ALIAS": "explicit", "BOOL": "true", "EXTRA": "extra", "NUMBER": "9007199254740993", "RENAMED": "mapped", "SHARED": "first"} {
					if got, err := provider.Get(key); err != nil || got != want {
						t.Errorf("Get(%s) did not return the expected value", key)
					}
				}
				t.Setenv("FALLBACK", "env")
				chain := NewChainProvider(provider, NewEnvProvider(""))
				if got, err := chain.Get("FALLBACK"); err != nil || got != "env" {
					t.Fatal("missing key did not fall through to env")
				}
			})
		}
	}
}

func TestVaultReauthenticatesOnForbidden(t *testing.T) {
	for _, status := range []int{http.StatusOK, http.StatusForbidden} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "token")
			if err := os.WriteFile(path, []byte("first-jwt"), 0600); err != nil {
				t.Fatal(err)
			}
			var logins, reads atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/v1/auth/jwt/login":
					login := logins.Add(1)
					var body map[string]string
					want := map[int32]string{1: "first-jwt", 2: "rotated-jwt"}[login]
					if json.NewDecoder(r.Body).Decode(&body) != nil || body["jwt"] != want {
						t.Error("expected current file token")
					}
					_, _ = fmt.Fprintf(w, `{"auth":{"client_token":"vault-token-%d"}}`, login)
				case "/v1/secret/data/application":
					read := reads.Add(1)
					if r.Header.Get("X-Vault-Token") != fmt.Sprintf("vault-token-%d", read) {
						t.Error("expected current Vault token")
					}
					if read == 1 {
						if err := os.WriteFile(path, []byte("rotated-jwt"), 0600); err != nil {
							t.Error(err)
						}
						w.WriteHeader(http.StatusForbidden)
						return
					}
					w.WriteHeader(status)
					if status == http.StatusOK {
						_, _ = fmt.Fprint(w, `{"data":{"data":{"KEY":"value"}}}`)
					} else {
						_, _ = fmt.Fprint(w, `{"errors":["denied rotated-jwt first-jwt vault-token-1 vault-token-2"]}`)
					}
				default:
					http.NotFound(w, r)
				}
			}))
			defer server.Close()
			provider := newTestVault(t, VaultOptions{Address: server.URL, Role: "forge", Token: identity.FileTokenSource{Path: path}})
			err := provider.Load(t.Context())
			if status == http.StatusOK && err != nil {
				t.Fatal(err)
			}
			if status == http.StatusForbidden {
				assertVaultError(t, err, "HTTP 403", "rotated-jwt", "first-jwt", "vault-token-1", "vault-token-2")
			}
			if logins.Load() != 2 || reads.Load() != 2 {
				t.Fatalf("unexpected request counts: logins=%d reads=%d", logins.Load(), reads.Load())
			}
		})
	}
}

func TestVaultRequestFailures(t *testing.T) {
	t.Setenv("FORGE_TEST_VAULT_TOKEN", "source-token")
	for _, tt := range []struct {
		name, msg string
		status    int
		wantReads int32
	}{
		{name: "404", status: 404, msg: "HTTP 404", wantReads: 1},
		{name: "500", status: 500, msg: "HTTP 500", wantReads: 3},
		{name: "429", status: 429, msg: "HTTP 429", wantReads: 1},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var reads atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				reads.Add(1)
				w.WriteHeader(tt.status)
				_, _ = fmt.Fprint(w, `{"errors":["diagnostic source-token secret-value"],"data":{"data":{"KEY":"secret-value"}}}`)
			}))
			defer server.Close()
			provider := newTestVault(t, VaultOptions{Address: server.URL, AuthMethod: "token"})
			err := provider.Load(t.Context())
			assertVaultError(t, err, tt.msg, "source-token", "secret-value")
			if !strings.Contains(err.Error(), "diagnostic") {
				t.Fatal("expected Vault diagnostic")
			}
			if got := reads.Load(); got != tt.wantReads {
				t.Fatalf("reads = %d, want %d", got, tt.wantReads)
			}
		})
	}

	t.Run("missing token file", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			t.Error("Vault was contacted without a token file")
			http.NotFound(w, r)
		}))
		defer server.Close()
		path := filepath.Join(t.TempDir(), "missing-token")
		provider := newTestVault(t, VaultOptions{
			Address: server.URL,
			Role:    "forge",
			Token:   identity.FileTokenSource{Path: path},
		})
		assertVaultError(t, provider.Load(t.Context()), path, "source-token")
	})

	t.Run("unreachable", func(t *testing.T) {
		server := httptest.NewServer(http.NotFoundHandler())
		server.Close()
		provider := newTestVault(t, VaultOptions{Address: server.URL, AuthMethod: "token"})
		assertVaultError(t, provider.Load(t.Context()), "vault request failed", "source-token")
	})

	t.Run("redirect", func(t *testing.T) {
		target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			t.Error("cross-host redirect was followed")
		}))
		defer target.Close()
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, target.URL, http.StatusTemporaryRedirect)
		}))
		defer server.Close()
		provider := newTestVault(t, VaultOptions{Address: server.URL, Role: "forge"})
		assertVaultError(t, provider.Load(t.Context()), "HTTP 307", "source-token")
	})

	t.Run("login error", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = fmt.Fprint(w, `{"errors":["rejected source-token issued-token"],"auth":{"client_token":"issued-token"}}`)
		}))
		defer server.Close()
		provider := newTestVault(t, VaultOptions{Address: server.URL, Role: "forge"})
		assertVaultError(t, provider.Load(t.Context()), "HTTP 401", "source-token", "issued-token")
	})
}

func newTestVault(t *testing.T, opts VaultOptions) *VaultProvider {
	t.Helper()
	if opts.Token == nil {
		opts.Token = identity.EnvTokenSource{Var: "FORGE_TEST_VAULT_TOKEN"}
	}
	if opts.Paths == nil {
		opts.Paths = []string{"application"}
	}
	provider, err := NewVaultProvider(opts)
	if err != nil {
		t.Fatal(err)
	}
	return provider
}

func assertVaultError(t *testing.T, err error, want string, sensitive ...string) {
	t.Helper()
	if err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("expected Vault error containing %q", want)
	}
	for _, value := range sensitive {
		if strings.Contains(err.Error(), value) {
			t.Fatal("Vault error contained sensitive data")
		}
	}
}
