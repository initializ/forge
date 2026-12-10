package identity

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestFileTokenSource(t *testing.T) {
	path := filepath.Join(t.TempDir(), "token")
	source := FileTokenSource{Path: path}
	for _, tt := range []struct {
		name, contents, want string
	}{
		{name: "missing"},
		{name: "initial", contents: " first\n", want: "first"},
		{name: "rotated", contents: "second\n", want: "second"},
		{name: "empty", contents: " \n"},
		{name: "oversized", contents: strings.Repeat("x", 8193)},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if tt.name != "missing" {
				if err := os.WriteFile(path, []byte(tt.contents), 0600); err != nil {
					t.Fatal(err)
				}
			}
			got, err := source.Token(context.Background())
			if got != tt.want || (err != nil) != (tt.want == "") {
				t.Fatalf("Token() returned %d bytes, error = %v", len(got), err)
			}
		})
	}
}

func TestEnvTokenSource(t *testing.T) {
	const name = "FORGE_TEST_IDENTITY_TOKEN"
	t.Setenv(name, "")
	source := EnvTokenSource{Var: name}
	if _, err := source.Token(context.Background()); err == nil {
		t.Fatal("expected error for empty value")
	}
	if err := os.Unsetenv(name); err != nil {
		t.Fatal(err)
	}
	if _, err := source.Token(context.Background()); err == nil || !strings.Contains(err.Error(), name) {
		t.Fatalf("expected unset token error naming %s, got %v", name, err)
	}
	t.Setenv(name, "value")
	if token, err := source.Token(context.Background()); err != nil || token != "value" {
		t.Fatal("expected configured token")
	}
}

func TestWorkloadTokenPath(t *testing.T) {
	t.Setenv("INITIALIZ_WORKLOAD_TOKEN_PATH", "")
	if got := WorkloadTokenPath(); got != "/var/run/secrets/initializ.ai/workload/token" {
		t.Fatalf("default path = %q", got)
	}
	t.Setenv("INITIALIZ_WORKLOAD_TOKEN_PATH", "/custom/token")
	if got := WorkloadTokenPath(); got != "/custom/token" {
		t.Fatalf("override path = %q", got)
	}
}
