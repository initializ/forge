---
title: "Secret Management"
description: "Encrypted secret storage and Vault KV v2 startup secrets."
order: 4
---

Forge provides encrypted secret management with per-agent isolation and interactive passphrase prompting.

## Encrypted Storage

Secrets are stored in AES-256-GCM encrypted files with Argon2id key derivation. The file format is `salt(16) || nonce(12) || ciphertext`, with the plaintext being a JSON key-value map.

```bash
# Store a secret (prompts for value securely)
forge secret set OPENAI_API_KEY

# Store with inline value
forge secret set SLACK_BOT_TOKEN xoxb-...

# Retrieve a secret (shows source: encrypted-file or env)
forge secret get OPENAI_API_KEY

# List all secret keys
forge secret list

# Delete a secret
forge secret delete OLD_KEY
```

## Per-Agent Secrets

Each agent can have its own encrypted secrets file at `<agent-dir>/.forge/secrets.enc`, separate from the global `~/.forge/secrets.enc`. Use the `--local` flag to operate on agent-local secrets:

```bash
cd my-agent

# Store a secret in the agent-local file
forge secret set OPENAI_API_KEY sk-agent1-key --local

# Different agent, different key
cd ../other-agent
forge secret set OPENAI_API_KEY sk-agent2-key --local
```

At runtime, secrets are resolved in order: **agent-local** -> **global** -> **environment variables**. This lets you override global defaults per agent.

## Provider Chain Validation

When the chain is built, each candidate encrypted-file provider is eagerly validated before being admitted:

| Candidate state | Result | Operator-visible signal |
|---|---|---|
| File absent (e.g. you never ran `forge secret set --global`) | Silently skipped | None |
| File present and decrypts with the active passphrase | Admitted; cache populated so subsequent reads reuse the cleartext | Normal operation |
| File present but decryption fails (wrong passphrase, corruption) | **Dropped from the chain** with a warning | `forge: skipping secrets provider that failed to load (path=..., error=...)` |

The drop-with-warning behavior prevents a stale `~/.forge/secrets.enc` — one encrypted with a passphrase you've since forgotten or from an unrelated project — from poisoning the chain and hiding the keys your agent-local file declares. The local file's keys still flow through to the agent. The warning tells you exactly which file to delete or re-encrypt.

This validation runs once per `forge run`, in both `OverlaySecretsToEnv` (pre-runner startup) and `Runner.buildSecretProvider` (in-runner).

## Vault KV v2

Add `vault` to `secrets.providers` to load secrets from Vault at startup. List KV paths relative to the mount.

```yaml
secrets:
  providers: [vault, env]
  vault:
    address: https://vault.example.com
    mount: secret
    paths: [agents/my-agent, agents/shared]
    key_prefix: FORGE_
    keys:
      OPENAI_API_KEY: openai_key
    timeout: 10s
    fail_open: false
    auth:
      method: jwt
      mount: jwt
      role: forge-agent
      token_file: /var/run/secrets/vault/token
```

Forge reads fields in path order and keeps the first occurrence of each field. Explicit `keys` entries map an environment variable name to a Vault field and take precedence over prefix-based names. With `key_prefix: FORGE_`, an unmapped field named `FORGE_SLACK_BOT_TOKEN` becomes `SLACK_BOT_TOKEN`. Forge exposes strings, numbers, and booleans. Existing environment values in the startup overlay take precedence.

### OIDC issuer and JWT login

Configure Vault's JWT auth mount to verify tokens using your issuer's OIDC discovery endpoint. Grant the Vault role a policy with only `read` on the required KV v2 API paths, such as `secret/data/agents/my-agent` and `secret/data/agents/shared`.

```sh
vault auth enable -path=jwt jwt
vault write auth/jwt/config oidc_discovery_url=https://issuer.example.com
vault write auth/jwt/role/forge-agent \
  role_type=jwt \
  bound_audiences=vault \
  user_claim=sub \
  bound_subject=system:serviceaccount:agents:my-agent \
  token_policies=forge-agent-read \
  token_ttl=5m
```

Set the role's audience and subject to match the projected token. In Initializ deployments, JWT auth defaults to the projected platform workload token at `/var/run/secrets/initializ.ai/workload/token` (or `INITIALIZ_WORKLOAD_TOKEN_PATH`). That token has audience `initializ:platform-token-endpoint`. To use it, bind that audience in the Vault role. To use the `vault` audience in the example, project a separate token with that audience and set `auth.token_file` to its path.

For direct Vault token authentication, set `auth.method: token` and supply a token file or environment variable. The environment variable defaults to `VAULT_TOKEN`. With either method, set at most one of `auth.token_file` and `auth.token_env`. `VAULT_ADDR` and `VAULT_NAMESPACE` fill in omitted address and namespace settings.

Vault load failures stop startup by default. Set `fail_open: true` to log a warning and continue with the remaining providers. Forge loads a startup snapshot, so restart the agent to pick up rotated KV values.

The pod's network policy must permit connections to the Vault endpoint. For example, the generated Kubernetes policy in allowlist mode permits outbound TCP 443 and 80. A Vault listener on port 8200 requires a deployment policy that permits that port.

## Skill-Declared Secrets

Skills declare env var requirements in `SKILL.md` (`metadata.forge.requires.env`). At startup the runtime overlays each declared key from the configured secret provider chain into the process environment, so the skill's script or `cli_execute` invocation finds it via `os.Getenv`.

The overlay key set is the union of:

- **Builtin keys** — LLM (`OPENAI_API_KEY`, `ANTHROPIC_API_KEY`, etc.), search (`TAVILY_API_KEY`, `PERPLEXITY_API_KEY`), and channel tokens (`SLACK_*`, `TELEGRAM_BOT_TOKEN`). Always attempted even when the provider can't enumerate (e.g. the `env` provider).
- **Provider-enumerated keys** — every key the provider exposes via `List()`. The encrypted-file provider returns whatever you've stored via `forge secret set`, so a skill declaring `ACME_API_TOKEN` works without any code change in forge.

```yaml
# skills/my-skill/SKILL.md
metadata:
  forge:
    requires:
      env:
        required: [ACME_API_TOKEN]
```

```bash
# Store the value once; runtime overlays it on every `forge run`.
forge secret --local set ACME_API_TOKEN my-secret-value
forge run
```

Existing values in the process environment are never overwritten — set `ACME_API_TOKEN` in your shell to override the encrypted store for one session.

## Runtime Passphrase Prompting

When `forge run` encounters encrypted secrets and no `FORGE_PASSPHRASE` environment variable is set, it prompts interactively:

```
$ forge run
Enter passphrase for encrypted secrets: ****
```

In non-interactive environments (CI/CD), set the passphrase via environment variable:

```bash
export FORGE_PASSPHRASE="my-passphrase"
forge run
```

## Smart Init Passphrase

`forge init` detects whether `~/.forge/secrets.enc` already exists:

- **First time**: prompts for passphrase + confirmation (new setup)
- **Subsequent**: prompts once and validates by attempting to decrypt the existing file

## Configuration

```yaml
secrets:
  providers:
    - encrypted-file          # AES-256-GCM encrypted file
    - env                     # Environment variables (fallback)
```

Secret files are automatically excluded from git (`.forge/` in `.gitignore`) and Docker builds (`*.enc` in `.dockerignore`).

## File Safety

- `.forge/` directories are automatically added to `.gitignore`
- `*.enc` files are excluded in `.dockerignore`
- Secret files never appear in container images
