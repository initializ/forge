package types

import "testing"

func TestParseForgeConfig_MaxContentBytes(t *testing.T) {
	cfg, err := ParseForgeConfig([]byte(`agent_id: tracing-content
version: 0.1.0
framework: forge
observability:
  tracing:
    max_content_bytes: 8192`))
	if err != nil {
		t.Fatalf("ParseForgeConfig: %v", err)
	}
	if got := cfg.Observability.Tracing.MaxContentBytes; got != 8192 {
		t.Errorf("MaxContentBytes = %d, want 8192", got)
	}
}

func TestParseForgeConfig_MessageFormat(t *testing.T) {
	cfg, err := ParseForgeConfig([]byte(`agent_id: tracing-content
version: 0.1.0
framework: forge
observability:
  tracing:
    message_format: otel`))
	if err != nil {
		t.Fatalf("ParseForgeConfig: %v", err)
	}
	if got := cfg.Observability.Tracing.MessageFormat; got != "otel" {
		t.Errorf("MessageFormat = %q, want otel", got)
	}
}
