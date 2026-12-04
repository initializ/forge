// Package identity provides sources for workload credentials.
package identity

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
)

// TokenSource supplies a credential on demand.
type TokenSource interface {
	Token(ctx context.Context) (string, error)
}

// FileTokenSource reads the current contents of a token file on every call.
type FileTokenSource struct {
	Path string
}

func (s FileTokenSource) Token(ctx context.Context) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	f, err := os.Open(s.Path)
	if err != nil {
		return "", err
	}
	defer func() { _ = f.Close() }()

	const limit = 8 << 10
	data, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil {
		return "", err
	}
	if len(data) > limit {
		return "", errors.New("token file exceeds 8 KiB")
	}
	token := strings.TrimSpace(string(data))
	if token == "" {
		return "", errors.New("token file is empty")
	}
	return token, nil
}

// EnvTokenSource reads a credential from the named environment variable.
type EnvTokenSource struct {
	Var string
}

func (s EnvTokenSource) Token(ctx context.Context) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	token := os.Getenv(s.Var)
	if token == "" {
		return "", fmt.Errorf("token environment variable %s is unset or empty", s.Var)
	}
	return token, nil
}

// WorkloadTokenPath returns the location of the Initializ projected token.
func WorkloadTokenPath() string {
	if path := os.Getenv("INITIALIZ_WORKLOAD_TOKEN_PATH"); path != "" {
		return path
	}
	return "/var/run/secrets/initializ.ai/workload/token"
}
