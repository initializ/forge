package secrets

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/initializ/forge/forge-core/identity"
)

// VaultOptions configures a Vault KV v2 startup snapshot.
type VaultOptions struct {
	Address    string
	Namespace  string
	Mount      string
	Paths      []string
	KeyPrefix  string
	Keys       map[string]string // secret key -> Vault field
	AuthMethod string
	AuthMount  string
	Role       string
	Token      identity.TokenSource
	Timeout    time.Duration
	HTTPClient *http.Client
}

// VaultProvider serves a snapshot of Vault KV v2 secrets.
type VaultProvider struct {
	opts   VaultOptions
	client http.Client

	mu     sync.RWMutex
	values map[string]string
}

// ValidVaultAddress reports whether address uses HTTPS or loopback HTTP.
func ValidVaultAddress(address string) bool {
	u, err := url.Parse(address)
	if err != nil || u.Hostname() == "" || u.User != nil || u.ForceQuery || u.RawQuery != "" || u.Fragment != "" {
		return false
	}
	host := u.Hostname()
	return u.Scheme == "https" || (u.Scheme == "http" &&
		(strings.EqualFold(host, "localhost") || net.ParseIP(host).IsLoopback()))
}

// ValidVaultPath reports whether path is relative to a KV v2 mount.
func ValidVaultPath(path string) bool {
	return strings.TrimSpace(path) != "" && !strings.Contains(path, "..") &&
		!strings.HasPrefix(path, "/") && !strings.HasPrefix(path, "data/")
}

var envKeyPattern = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// ValidSecretEnvKey reports whether key is a valid environment variable name.
func ValidSecretEnvKey(key string) bool { return envKeyPattern.MatchString(key) }

// NewVaultProvider validates the connection options without contacting Vault.
func NewVaultProvider(opts VaultOptions) (*VaultProvider, error) {
	if !ValidVaultAddress(opts.Address) {
		return nil, errors.New("vault address must use HTTPS or loopback HTTP")
	}
	if len(opts.Paths) == 0 {
		return nil, errors.New("vault requires at least one path")
	}
	for _, path := range opts.Paths {
		if !ValidVaultPath(path) {
			return nil, errors.New("vault paths must be relative to the KV v2 mount")
		}
	}
	if opts.Mount == "" {
		opts.Mount = "secret"
	}
	if opts.AuthMount == "" {
		opts.AuthMount = "jwt"
	}
	if !ValidVaultPath(opts.Mount) || !ValidVaultPath(opts.AuthMount) {
		return nil, errors.New("vault mount or auth mount is invalid")
	}
	if opts.AuthMethod == "" {
		opts.AuthMethod = "jwt"
	}
	switch opts.AuthMethod {
	case "jwt":
		if opts.Role == "" {
			return nil, errors.New("vault JWT authentication requires a role")
		}
	case "token":
	default:
		return nil, errors.New("vault auth method must be jwt or token")
	}
	if opts.Token == nil {
		return nil, errors.New("vault requires a token source")
	}
	if opts.Timeout < 0 || opts.Timeout > time.Minute {
		return nil, errors.New("vault timeout must be between 0 and 60s")
	}

	var client http.Client
	if opts.HTTPClient != nil {
		client = *opts.HTTPClient
	}
	if opts.Timeout != 0 {
		client.Timeout = opts.Timeout
	} else if client.Timeout == 0 {
		client.Timeout = 10 * time.Second
	}
	checkRedirect := client.CheckRedirect
	client.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		origin := via[0].URL
		if !strings.EqualFold(req.URL.Host, origin.Host) || req.URL.Scheme != origin.Scheme || req.URL.User != nil {
			return http.ErrUseLastResponse
		}
		if checkRedirect != nil {
			return checkRedirect(req, via)
		}
		if len(via) >= 10 {
			return http.ErrUseLastResponse
		}
		return nil
	}
	opts.Paths = slices.Clone(opts.Paths)
	opts.Keys = maps.Clone(opts.Keys)
	return &VaultProvider{opts: opts, client: client}, nil
}

func (p *VaultProvider) Name() string { return "vault" }

func (p *VaultProvider) Get(key string) (string, error) {
	p.mu.RLock()
	defer p.mu.RUnlock()
	if p.values == nil {
		return "", errors.New("vault secrets have not been loaded")
	}
	value, ok := p.values[key]
	if !ok {
		return "", &ErrSecretNotFound{Key: key, Provider: p.Name()}
	}
	return value, nil
}

func (p *VaultProvider) List() ([]string, error) {
	p.mu.RLock()
	defer p.mu.RUnlock()
	if p.values == nil {
		return nil, errors.New("vault secrets have not been loaded")
	}
	keys := make([]string, 0, len(p.values))
	for key := range p.values {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	return keys, nil
}

type vaultRequestError struct {
	message string
	status  int
	retry   bool
}

func (e *vaultRequestError) Error() string { return e.message }

// Load authenticates and reads every configured path before publishing a snapshot.
func (p *VaultProvider) Load(ctx context.Context) error {
	p.mu.Lock()
	defer p.mu.Unlock()

	var sensitive []string
	for attempt := 0; ; attempt++ {
		fields, err := p.load(ctx, &sensitive)
		if err == nil {
			p.values = p.mapFields(fields)
			return nil
		}
		var failure *vaultRequestError
		if attempt == 2 || !errors.As(err, &failure) || !failure.retry {
			return err
		}
		timer := time.NewTimer(time.Duration(attempt+1) * 50 * time.Millisecond)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
}

func (p *VaultProvider) load(ctx context.Context, sensitive *[]string) (map[string]any, error) {
	fields := make(map[string]any)
	token, err := p.login(ctx, sensitive)
	if err != nil {
		return nil, err
	}
	for _, path := range p.opts.Paths {
		endpoint := p.endpoint(p.opts.Mount, "data", path)
		data, err := p.read(ctx, endpoint, token, *sensitive)
		var failure *vaultRequestError
		if errors.As(err, &failure) && failure.status == http.StatusForbidden {
			token, err = p.login(ctx, sensitive)
			if err != nil {
				return nil, err
			}
			data, err = p.read(ctx, endpoint, token, *sensitive)
		}
		if err != nil {
			return nil, err
		}
		for field, value := range data {
			if scalar, ok := vaultScalar(value); ok {
				*sensitive = append(*sensitive, scalar)
			}
			if _, exists := fields[field]; !exists {
				fields[field] = value
			}
		}
	}
	return fields, nil
}

func (p *VaultProvider) login(ctx context.Context, sensitive *[]string) (string, error) {
	token, err := p.opts.Token.Token(ctx)
	if err != nil || token == "" {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		if err != nil {
			// Token source errors carry the file path or env var name, never the token.
			return "", fmt.Errorf("could not read Vault authentication token: %w", err)
		}
		return "", errors.New("could not read Vault authentication token")
	}
	*sensitive = append(*sensitive, token)
	if p.opts.AuthMethod == "token" {
		return token, nil
	}

	body, _ := json.Marshal(map[string]string{"role": p.opts.Role, "jwt": token})
	var result struct {
		Auth struct {
			ClientToken string `json:"client_token"`
		}
	}
	if err := p.request(ctx, http.MethodPost, p.endpoint("auth", p.opts.AuthMount, "login"), "", body, &result, *sensitive); err != nil {
		return "", err
	}
	if result.Auth.ClientToken == "" {
		return "", errors.New("vault login response is missing auth.client_token")
	}
	*sensitive = append(*sensitive, result.Auth.ClientToken)
	return result.Auth.ClientToken, nil
}

func (p *VaultProvider) read(ctx context.Context, endpoint, token string, sensitive []string) (map[string]any, error) {
	var result struct {
		Data struct {
			Data map[string]any
		}
	}
	if err := p.request(ctx, http.MethodGet, endpoint, token, nil, &result, sensitive); err != nil {
		return nil, err
	}
	if result.Data.Data == nil {
		return nil, errors.New("vault KV v2 response is missing data.data")
	}
	return result.Data.Data, nil
}

func (p *VaultProvider) endpoint(parts ...string) string {
	segments := strings.Split(strings.Join(parts, "/"), "/")
	for i, segment := range segments {
		segments[i] = url.PathEscape(segment)
	}
	return strings.TrimRight(p.opts.Address, "/") + "/v1/" + strings.Join(segments, "/")
}

func (p *VaultProvider) request(ctx context.Context, method, endpoint, token string, body []byte, result any, sensitive []string) error {
	req, err := http.NewRequestWithContext(ctx, method, endpoint, bytes.NewReader(body))
	if err != nil {
		return errors.New("could not create Vault request")
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		req.Header.Set("X-Vault-Token", token)
	}
	if p.opts.Namespace != "" {
		req.Header.Set("X-Vault-Namespace", p.opts.Namespace)
	}
	resp, err := p.client.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return &vaultRequestError{message: "vault request failed", retry: isVaultNetworkError(err)}
	}
	defer func() { _ = resp.Body.Close() }()

	const limit = 1 << 20
	data, err := io.ReadAll(io.LimitReader(resp.Body, limit))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		var reply struct {
			Errors []string
			Data   struct{ Data map[string]any }
			Auth   struct {
				ClientToken string `json:"client_token"`
			}
		}
		if err == nil && len(data) < limit {
			decoder := json.NewDecoder(bytes.NewReader(data))
			decoder.UseNumber()
			if decoder.Decode(&reply) != nil {
				reply.Errors = nil
			}
		}
		message := fmt.Sprintf("vault returned HTTP %d", resp.StatusCode)
		if len(reply.Errors) > 0 {
			values := append(slices.Clone(sensitive), reply.Auth.ClientToken)
			for _, raw := range reply.Data.Data {
				if value, ok := vaultScalar(raw); ok {
					values = append(values, value)
				}
			}
			slices.SortFunc(values, func(a, b string) int { return len(b) - len(a) })
			var replacements []string
			for _, value := range values {
				if value != "" {
					replacements = append(replacements, value, "[redacted]")
				}
			}
			details := strings.NewReplacer(replacements...).Replace(strings.Join(reply.Errors, ", "))
			message += ": " + strconv.Quote(details)
		}
		return &vaultRequestError{message: message, status: resp.StatusCode, retry: resp.StatusCode >= 500 && resp.StatusCode <= 599}
	}
	if err != nil {
		return &vaultRequestError{message: "could not read Vault response", retry: isVaultNetworkError(err)}
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.UseNumber()
	if len(data) == limit || decoder.Decode(result) != nil || decoder.Decode(new(any)) != io.EOF {
		return errors.New("invalid or oversized Vault response")
	}
	return nil
}

func isVaultNetworkError(err error) bool {
	var urlErr *url.Error
	if errors.As(err, &urlErr) {
		err = urlErr.Err
	}
	var networkErr net.Error
	return errors.As(err, &networkErr) || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, io.EOF)
}

func (p *VaultProvider) mapFields(fields map[string]any) map[string]string {
	values := make(map[string]string)
	mapped := make(map[string]bool)
	for key, field := range p.opts.Keys {
		mapped[field] = true
		if value, ok := vaultScalar(fields[field]); ok && ValidSecretEnvKey(key) {
			values[key] = value
		}
	}
	for field, raw := range fields {
		key, ok := strings.CutPrefix(field, p.opts.KeyPrefix)
		if !ok || mapped[field] || !ValidSecretEnvKey(field) || !ValidSecretEnvKey(key) {
			continue
		}
		if _, reserved := p.opts.Keys[key]; reserved {
			continue
		}
		if value, ok := vaultScalar(raw); ok {
			values[key] = value
		}
	}
	return values
}

func vaultScalar(raw any) (string, bool) {
	switch v := raw.(type) {
	case string:
		return v, true
	case json.Number:
		return v.String(), true
	case bool:
		return strconv.FormatBool(v), true
	default:
		return "", false
	}
}
