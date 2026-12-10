package runtime

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sync"

	"github.com/initializ/forge/forge-core/identity"
	"github.com/initializ/forge/forge-core/secrets"
	"github.com/initializ/forge/forge-core/types"
)

// Both overlays use the same startup config. Share the snapshot (or the load
// failure) for that config, while keeping separately prepared agents isolated.
var startupVaultProviders sync.Map // *types.VaultSecretsConfig -> func() (*secrets.VaultProvider, error)

func startupVaultProvider(ctx context.Context, cfg *types.ForgeConfig, warn func(string, map[string]any)) (*secrets.VaultProvider, error) {
	vault := cfg.Secrets.Vault
	if vault == nil {
		return nil, errors.New("vault provider requires a secrets.vault block")
	}
	load := sync.OnceValues(func() (*secrets.VaultProvider, error) {
		provider, err := buildVaultProvider(vault)
		if err == nil {
			err = provider.Load(ctx)
		}
		if err != nil {
			if vault.FailOpen {
				warn("skipping secrets provider that failed to load", map[string]any{"provider": "vault", "error": err.Error()})
				return nil, nil
			}
			return nil, fmt.Errorf("loading Vault secrets: %w", err)
		}
		return provider, nil
	})
	cached, _ := startupVaultProviders.LoadOrStore(vault, load)
	return cached.(func() (*secrets.VaultProvider, error))()
}

func buildVaultProvider(cfg *types.VaultSecretsConfig) (*secrets.VaultProvider, error) {
	address, namespace := cfg.Address, cfg.Namespace
	if address == "" {
		address = os.Getenv("VAULT_ADDR")
	}
	if namespace == "" {
		namespace = os.Getenv("VAULT_NAMESPACE")
	}

	var token identity.TokenSource
	switch {
	case cfg.Auth.TokenFile != "":
		token = identity.FileTokenSource{Path: cfg.Auth.TokenFile}
	case cfg.Auth.TokenEnv != "":
		token = identity.EnvTokenSource{Var: cfg.Auth.TokenEnv}
	case cfg.Auth.Method == "token":
		token = identity.EnvTokenSource{Var: "VAULT_TOKEN"}
	default:
		token = identity.FileTokenSource{Path: identity.WorkloadTokenPath()}
	}

	// The constructor fills in the default mount, auth method, auth mount,
	// and request timeout when the corresponding options are empty.
	return secrets.NewVaultProvider(secrets.VaultOptions{
		Address: address, Namespace: namespace, Mount: cfg.Mount, Paths: cfg.Paths,
		KeyPrefix: cfg.KeyPrefix, Keys: cfg.Keys, AuthMethod: cfg.Auth.Method,
		AuthMount: cfg.Auth.Mount, Role: cfg.Auth.Role, Token: token, Timeout: cfg.Timeout,
	})
}
