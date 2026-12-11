package cmd

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"text/template"

	"github.com/initializ/forge/forge-cli/config"
	"github.com/initializ/forge/forge-cli/templates"
)

func TestParseSkillsFileHeadings(t *testing.T) {
	content := `# My Agent Skills

## Tool: web_search

A tool for searching the web.

## Tool: sql_query

A tool for running SQL queries.
`
	path := writeTempFile(t, "skills.md", content)
	tools, err := parseSkillsFile(path)
	if err != nil {
		t.Fatalf("parseSkillsFile error: %v", err)
	}
	if len(tools) != 2 {
		t.Fatalf("expected 2 tools, got %d", len(tools))
	}
	if tools[0].Name != "web_search" {
		t.Errorf("expected tool[0].Name = web_search, got %q", tools[0].Name)
	}
	if tools[1].Name != "sql_query" {
		t.Errorf("expected tool[1].Name = sql_query, got %q", tools[1].Name)
	}
}

func TestParseSkillsFileListItems(t *testing.T) {
	content := `# Tools

- calculator
- translator
`
	path := writeTempFile(t, "skills.md", content)
	tools, err := parseSkillsFile(path)
	if err != nil {
		t.Fatalf("parseSkillsFile error: %v", err)
	}
	if len(tools) != 2 {
		t.Fatalf("expected 2 tools, got %d", len(tools))
	}
	if tools[0].Name != "calculator" {
		t.Errorf("expected tool[0].Name = calculator, got %q", tools[0].Name)
	}
	if tools[1].Name != "translator" {
		t.Errorf("expected tool[1].Name = translator, got %q", tools[1].Name)
	}
}

func TestParseSkillsFileMixed(t *testing.T) {
	content := `# Skills

## Tool: api_client

Calls APIs.

# Other

- helper_util
`
	path := writeTempFile(t, "skills.md", content)
	tools, err := parseSkillsFile(path)
	if err != nil {
		t.Fatalf("parseSkillsFile error: %v", err)
	}
	if len(tools) != 2 {
		t.Fatalf("expected 2 tools, got %d", len(tools))
	}
	if tools[0].Name != "api_client" {
		t.Errorf("expected tool[0].Name = api_client, got %q", tools[0].Name)
	}
	if tools[1].Name != "helper_util" {
		t.Errorf("expected tool[1].Name = helper_util, got %q", tools[1].Name)
	}
}

func TestCollectNonInteractiveMissingName(t *testing.T) {
	opts := &initOptions{Framework: "forge", ModelProvider: "openai", EnvVars: map[string]string{}}
	err := collectNonInteractive(opts)
	if err == nil {
		t.Fatal("expected error for missing name")
	}
}

func TestCollectNonInteractiveFrameworkDefaults(t *testing.T) {
	opts := &initOptions{Name: "test", ModelProvider: "openai", EnvVars: map[string]string{}}
	err := collectNonInteractive(opts)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if opts.Framework != "forge" {
		t.Errorf("expected framework forge, got %q", opts.Framework)
	}
}

func TestCollectNonInteractiveMissingProvider(t *testing.T) {
	opts := &initOptions{Name: "test", EnvVars: map[string]string{}}
	err := collectNonInteractive(opts)
	if err == nil {
		t.Fatal("expected error for missing model-provider")
	}
}

func TestCollectNonInteractiveInvalidFramework(t *testing.T) {
	opts := &initOptions{Name: "test", Framework: "invalid", ModelProvider: "openai", EnvVars: map[string]string{}}
	err := collectNonInteractive(opts)
	if err == nil {
		t.Fatal("expected error for invalid framework")
	}
}

func TestCollectNonInteractiveCrewAIGoLanguage(t *testing.T) {
	opts := &initOptions{Name: "test", Framework: "crewai", Language: "go", ModelProvider: "openai", EnvVars: map[string]string{}}
	err := collectNonInteractive(opts)
	if err == nil {
		t.Fatal("expected error for crewai with go language")
	}
}

func TestCollectNonInteractiveLangchainTypeScript(t *testing.T) {
	opts := &initOptions{Name: "test", Framework: "langchain", Language: "typescript", ModelProvider: "openai", EnvVars: map[string]string{}}
	err := collectNonInteractive(opts)
	if err == nil {
		t.Fatal("expected error for langchain with typescript language")
	}
}

func TestCollectNonInteractiveForgeDefaults(t *testing.T) {
	opts := &initOptions{Name: "test", ModelProvider: "openai", EnvVars: map[string]string{}}
	err := collectNonInteractive(opts)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if opts.Framework != "forge" {
		t.Errorf("expected default framework forge, got %q", opts.Framework)
	}
}

func TestCollectNonInteractive_WithTools(t *testing.T) {
	opts := &initOptions{
		Name:          "test",
		ModelProvider: "openai",
		BuiltinTools:  []string{"web_search", "http_request"},
		EnvVars:       map[string]string{},
	}
	err := collectNonInteractive(opts)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(opts.BuiltinTools) != 2 {
		t.Errorf("expected 2 builtin tools, got %d", len(opts.BuiltinTools))
	}
}

func TestCollectNonInteractive_WithSkills(t *testing.T) {
	opts := &initOptions{
		Name:          "test",
		ModelProvider: "openai",
		Skills:        []string{"github", "weather"},
		EnvVars:       map[string]string{},
	}
	err := collectNonInteractive(opts)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(opts.Skills) != 2 {
		t.Errorf("expected 2 skills, got %d", len(opts.Skills))
	}
}

func TestCollectNonInteractive_RequiresName(t *testing.T) {
	opts := &initOptions{
		Framework:     "forge",
		ModelProvider: "openai",
		EnvVars:       map[string]string{},
	}
	err := collectNonInteractive(opts)
	if err == nil {
		t.Fatal("expected error for missing name")
	}
	if !strings.Contains(err.Error(), "--name") {
		t.Errorf("expected error about --name, got: %v", err)
	}
}

func TestGetFileManifestCrewAI(t *testing.T) {
	opts := &initOptions{Framework: "crewai", Language: "python"}
	files := getFileManifest(opts)
	assertContainsTemplate(t, files, "crewai/agent.py.tmpl")
	assertContainsTemplate(t, files, "crewai/example_tool.py.tmpl")
}

func TestGetFileManifestLangchain(t *testing.T) {
	opts := &initOptions{Framework: "langchain", Language: "python"}
	files := getFileManifest(opts)
	assertContainsTemplate(t, files, "langchain/agent.py.tmpl")
	assertContainsTemplate(t, files, "langchain/example_tool.py.tmpl")
}

func TestGetFileManifestForge(t *testing.T) {
	opts := &initOptions{Framework: "forge"}
	files := getFileManifest(opts)
	// Forge framework should have common files but no entrypoint scaffolding
	assertContainsTemplate(t, files, "forge.yaml.tmpl")
	assertContainsTemplate(t, files, "gitignore.tmpl")
	// Should NOT have agent.py or similar
	for _, f := range files {
		if f.OutputPath == "agent.py" || f.OutputPath == "agent.ts" || f.OutputPath == "main.go" {
			t.Errorf("forge framework should not scaffold %s", f.OutputPath)
		}
	}
}

func TestGetFileManifestCommonFiles(t *testing.T) {
	opts := &initOptions{Framework: "forge"}
	files := getFileManifest(opts)
	assertContainsTemplate(t, files, "forge.yaml.tmpl")
	assertContainsTemplate(t, files, "env.example.tmpl")
	assertContainsTemplate(t, files, "gitignore.tmpl")
}

func TestScaffoldIntegration(t *testing.T) {
	tmpDir := t.TempDir()
	origDir, _ := os.Getwd()
	if err := os.Chdir(tmpDir); err != nil {
		t.Fatalf("chdir: %v", err)
	}
	defer func() { _ = os.Chdir(origDir) }()

	opts := &initOptions{
		Name:          "Test Agent",
		AgentID:       "test-agent",
		Framework:     "forge",
		ModelProvider: "openai",
		Channels:      []string{"slack"},
		Tools: []toolEntry{
			{Name: "web_search", Type: "custom"},
		},
		EnvVars:        map[string]string{},
		NonInteractive: true,
	}

	err := scaffold(opts)
	if err != nil {
		t.Fatalf("scaffold error: %v", err)
	}

	// Verify all expected files exist (forge framework has no entrypoint files)
	expectedFiles := []string{
		"forge.yaml",
		".env.example",
		".gitignore",
	}

	for _, f := range expectedFiles {
		path := filepath.Join("test-agent", f)
		if _, err := os.Stat(path); os.IsNotExist(err) {
			t.Errorf("expected file %s to exist", path)
		}
	}

	// Verify forge.yaml is parseable by LoadForgeConfig
	cfg, err := config.LoadForgeConfig(filepath.Join("test-agent", "forge.yaml"))
	if err != nil {
		t.Fatalf("LoadForgeConfig error: %v", err)
	}
	if cfg.AgentID != "test-agent" {
		t.Errorf("expected agent_id = test-agent, got %q", cfg.AgentID)
	}
	if cfg.Framework != "forge" {
		t.Errorf("expected framework = forge, got %q", cfg.Framework)
	}
	if cfg.Entrypoint != "" {
		t.Errorf("expected empty entrypoint for forge framework, got %q", cfg.Entrypoint)
	}
	if cfg.Model.Provider != "openai" {
		t.Errorf("expected model.provider = openai, got %q", cfg.Model.Provider)
	}
	if len(cfg.Channels) != 1 || cfg.Channels[0] != "slack" {
		t.Errorf("expected channels = [slack], got %v", cfg.Channels)
	}
	if len(cfg.Tools) != 1 || cfg.Tools[0].Name != "web_search" {
		t.Errorf("expected tools = [{web_search custom}], got %v", cfg.Tools)
	}
}

func TestScaffoldLangchainWithSkills(t *testing.T) {
	tmpDir := t.TempDir()
	origDir, _ := os.Getwd()
	if err := os.Chdir(tmpDir); err != nil {
		t.Fatalf("chdir: %v", err)
	}
	defer func() { _ = os.Chdir(origDir) }()

	opts := &initOptions{
		Name:          "My Agent",
		AgentID:       "my-agent",
		Framework:     "langchain",
		Language:      "python",
		ModelProvider: "anthropic",
		Tools: []toolEntry{
			{Name: "api_caller", Type: "custom"},
		},
		EnvVars:        map[string]string{},
		NonInteractive: true,
	}

	err := scaffold(opts)
	if err != nil {
		t.Fatalf("scaffold error: %v", err)
	}

	cfg, err := config.LoadForgeConfig(filepath.Join("my-agent", "forge.yaml"))
	if err != nil {
		t.Fatalf("LoadForgeConfig error: %v", err)
	}
	if cfg.Entrypoint != "python agent.py" {
		t.Errorf("expected entrypoint = 'python agent.py', got %q", cfg.Entrypoint)
	}
	if cfg.Model.Provider != "anthropic" {
		t.Errorf("expected model.provider = anthropic, got %q", cfg.Model.Provider)
	}
}

func TestScaffold_GeneratesEnvFile(t *testing.T) {
	tmpDir := t.TempDir()
	origDir, _ := os.Getwd()
	if err := os.Chdir(tmpDir); err != nil {
		t.Fatalf("chdir: %v", err)
	}
	defer func() { _ = os.Chdir(origDir) }()

	opts := &initOptions{
		Name:           "env-test",
		AgentID:        "env-test",
		Framework:      "forge",
		ModelProvider:  "openai",
		APIKey:         "sk-test123",
		EnvVars:        map[string]string{"OPENAI_API_KEY": "sk-test123"},
		NonInteractive: true,
	}

	err := scaffold(opts)
	if err != nil {
		t.Fatalf("scaffold error: %v", err)
	}

	envPath := filepath.Join("env-test", ".env")
	content, err := os.ReadFile(envPath)
	if err != nil {
		t.Fatalf("reading .env: %v", err)
	}
	if !strings.Contains(string(content), "OPENAI_API_KEY=sk-test123") {
		t.Errorf("expected .env to contain OPENAI_API_KEY=sk-test123, got:\n%s", content)
	}
}

func TestScaffold_VendorsSkills(t *testing.T) {
	tmpDir := t.TempDir()
	origDir, _ := os.Getwd()
	if err := os.Chdir(tmpDir); err != nil {
		t.Fatalf("chdir: %v", err)
	}
	defer func() { _ = os.Chdir(origDir) }()

	opts := &initOptions{
		Name:           "skill-test",
		AgentID:        "skill-test",
		Framework:      "forge",
		ModelProvider:  "openai",
		Skills:         []string{"github"},
		EnvVars:        map[string]string{},
		NonInteractive: true,
	}

	err := scaffold(opts)
	if err != nil {
		t.Fatalf("scaffold error: %v", err)
	}

	skillPath := filepath.Join("skill-test", "skills", "github", "SKILL.md")
	content, err := os.ReadFile(skillPath)
	if err != nil {
		t.Fatalf("reading vendored skill: %v", err)
	}
	if !strings.Contains(string(content), "## Tool: github_create_issue") {
		t.Errorf("vendored SKILL.md missing expected tool heading")
	}
}

func TestScaffold_FromSkillDir(t *testing.T) {
	tmpDir := t.TempDir()
	origDir, _ := os.Getwd()
	if err := os.Chdir(tmpDir); err != nil {
		t.Fatalf("chdir: %v", err)
	}
	defer func() { _ = os.Chdir(origDir) }()

	// An external skill folder with a script and a reference file.
	srcDir := filepath.Join(t.TempDir(), "external-skill")
	if err := os.MkdirAll(filepath.Join(srcDir, "scripts"), 0o755); err != nil {
		t.Fatal(err)
	}
	skillMD := "---\nname: my-imported\ndescription: imported skill\n" +
		"metadata:\n  forge:\n    egress_domains:\n      - imported.example.com\n---\n" +
		"## Tool: do_thing\n**Input:** x (string)\n**Output:** y\n"
	if err := os.WriteFile(filepath.Join(srcDir, "SKILL.md"), []byte(skillMD), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(srcDir, "scripts", "do-thing.py"), []byte("print(1)\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(srcDir, "notes.md"), []byte("reference"), 0o644); err != nil {
		t.Fatal(err)
	}

	opts := &initOptions{
		Name:           "import-agent",
		AgentID:        "import-agent",
		Framework:      "forge",
		ModelProvider:  "openai",
		SkillDir:       srcDir,
		EnvVars:        map[string]string{},
		NonInteractive: true,
	}
	if err := scaffold(opts); err != nil {
		t.Fatalf("scaffold error: %v", err)
	}

	skillDir := filepath.Join("import-agent", "skills", "my-imported")
	if _, err := os.Stat(filepath.Join(skillDir, "SKILL.md")); err != nil {
		t.Errorf("imported SKILL.md missing: %v", err)
	}
	if _, err := os.Stat(filepath.Join(skillDir, "scripts", "do-thing.py")); err != nil {
		t.Errorf("imported script missing: %v", err)
	}
	if _, err := os.Stat(filepath.Join(skillDir, "notes.md")); err != nil {
		t.Errorf("imported reference file missing: %v", err)
	}
	// Skill egress merged into the freshly-scaffolded forge.yaml.
	fy, _ := os.ReadFile(filepath.Join("import-agent", "forge.yaml"))
	if !strings.Contains(string(fy), "imported.example.com") {
		t.Errorf("skill egress not merged into forge.yaml:\n%s", fy)
	}
}

func TestScaffold_EgressInForgeYAML(t *testing.T) {
	tmpDir := t.TempDir()
	origDir, _ := os.Getwd()
	if err := os.Chdir(tmpDir); err != nil {
		t.Fatalf("chdir: %v", err)
	}
	defer func() { _ = os.Chdir(origDir) }()

	opts := &initOptions{
		Name:           "egress-test",
		AgentID:        "egress-test",
		Framework:      "forge",
		ModelProvider:  "openai",
		Channels:       []string{"slack"},
		BuiltinTools:   []string{"web_search"},
		EnvVars:        map[string]string{},
		NonInteractive: true,
	}

	err := scaffold(opts)
	if err != nil {
		t.Fatalf("scaffold error: %v", err)
	}

	content, err := os.ReadFile(filepath.Join("egress-test", "forge.yaml"))
	if err != nil {
		t.Fatalf("reading forge.yaml: %v", err)
	}
	yamlStr := string(content)
	if !strings.Contains(yamlStr, "allowed_domains") {
		t.Error("forge.yaml missing egress allowed_domains section")
	}
	if !strings.Contains(yamlStr, "api.openai.com") {
		t.Error("forge.yaml missing api.openai.com in egress domains")
	}
	if !strings.Contains(yamlStr, "api.tavily.com") {
		t.Error("forge.yaml missing api.tavily.com in egress domains")
	}
}

func TestScaffold_ModelGatewayInForgeYAML(t *testing.T) {
	tmpDir := t.TempDir()
	origDir, _ := os.Getwd()
	if err := os.Chdir(tmpDir); err != nil {
		t.Fatalf("chdir: %v", err)
	}
	defer func() { _ = os.Chdir(origDir) }()

	// With a gateway (settings models.gateway, #454): base_url + auth_scheme +
	// auth_header_name land in the model block.
	opts := &initOptions{
		Name:                "gw-test",
		AgentID:             "gw-test",
		Framework:           "forge",
		ModelProvider:       "anthropic",
		ModelBaseURL:        "https://gw.corp/v1",
		ModelAuthScheme:     "apikey_header",
		ModelAuthHeaderName: "apikey",
		EnvVars:             map[string]string{},
		NonInteractive:      true,
	}
	if err := scaffold(opts); err != nil {
		t.Fatalf("scaffold error: %v", err)
	}
	content, err := os.ReadFile(filepath.Join("gw-test", "forge.yaml"))
	if err != nil {
		t.Fatalf("reading forge.yaml: %v", err)
	}
	for _, want := range []string{"base_url: https://gw.corp/v1", "auth_scheme: apikey_header", "auth_header_name: apikey"} {
		if !strings.Contains(string(content), want) {
			t.Errorf("forge.yaml missing %q:\n%s", want, content)
		}
	}

	// Without a gateway: none of those keys appear (provider default endpoint).
	opts2 := &initOptions{
		Name:           "nogw-test",
		AgentID:        "nogw-test",
		Framework:      "forge",
		ModelProvider:  "anthropic",
		EnvVars:        map[string]string{},
		NonInteractive: true,
	}
	if err := scaffold(opts2); err != nil {
		t.Fatalf("scaffold error: %v", err)
	}
	content2, err := os.ReadFile(filepath.Join("nogw-test", "forge.yaml"))
	if err != nil {
		t.Fatalf("reading forge.yaml: %v", err)
	}
	for _, absent := range []string{"base_url:", "auth_scheme:", "auth_header_name:"} {
		if strings.Contains(string(content2), absent) {
			t.Errorf("forge.yaml should omit %q when no gateway is set:\n%s", absent, content2)
		}
	}
}

func TestScaffold_CompressionInForgeYAML(t *testing.T) {
	tmpDir := t.TempDir()
	origDir, _ := os.Getwd()
	if err := os.Chdir(tmpDir); err != nil {
		t.Fatalf("chdir: %v", err)
	}
	defer func() { _ = os.Chdir(origDir) }()

	// With --compression: the block is written enabled.
	opts := &initOptions{
		Name:           "comp-test",
		AgentID:        "comp-test",
		Framework:      "forge",
		ModelProvider:  "openai",
		EnvVars:        map[string]string{},
		NonInteractive: true,
		Compression:    true,
	}
	if err := scaffold(opts); err != nil {
		t.Fatalf("scaffold error: %v", err)
	}
	content, err := os.ReadFile(filepath.Join("comp-test", "forge.yaml"))
	if err != nil {
		t.Fatalf("reading forge.yaml: %v", err)
	}
	if !strings.Contains(string(content), "compression:") ||
		!strings.Contains(string(content), "enabled: true") {
		t.Errorf("forge.yaml missing compression block:\n%s", content)
	}

	// Without it: no compression block (off by default).
	opts2 := &initOptions{
		Name:           "nocomp-test",
		AgentID:        "nocomp-test",
		Framework:      "forge",
		ModelProvider:  "openai",
		EnvVars:        map[string]string{},
		NonInteractive: true,
	}
	if err := scaffold(opts2); err != nil {
		t.Fatalf("scaffold error: %v", err)
	}
	content2, err := os.ReadFile(filepath.Join("nocomp-test", "forge.yaml"))
	if err != nil {
		t.Fatalf("reading forge.yaml: %v", err)
	}
	if strings.Contains(string(content2), "compression:") {
		t.Errorf("forge.yaml should not contain a compression block by default:\n%s", content2)
	}
}

func TestScaffold_GitignoreIncludesEnv(t *testing.T) {
	tmpDir := t.TempDir()
	origDir, _ := os.Getwd()
	if err := os.Chdir(tmpDir); err != nil {
		t.Fatalf("chdir: %v", err)
	}
	defer func() { _ = os.Chdir(origDir) }()

	opts := &initOptions{
		Name:           "gi-test",
		AgentID:        "gi-test",
		Framework:      "forge",
		ModelProvider:  "openai",
		EnvVars:        map[string]string{},
		NonInteractive: true,
	}

	err := scaffold(opts)
	if err != nil {
		t.Fatalf("scaffold error: %v", err)
	}

	content, err := os.ReadFile(filepath.Join("gi-test", ".gitignore"))
	if err != nil {
		t.Fatalf("reading .gitignore: %v", err)
	}
	if !strings.Contains(string(content), ".env") {
		t.Error(".gitignore missing .env entry")
	}
}

func TestDeriveEgressDomains(t *testing.T) {
	opts := &initOptions{
		ModelProvider: "openai",
		Channels:      []string{"slack"},
		BuiltinTools:  []string{"web_search"},
		EnvVars:       map[string]string{},
	}

	skillInfos := lookupSelectedSkills([]string{"github"})
	domains := deriveEgressDomains(opts, skillInfos)

	expected := map[string]bool{
		"api.openai.com":        true,
		"slack.com":             true,
		"wss-primary.slack.com": true,
		"api.slack.com":         true,
		"files.slack.com":       true,
		"api.tavily.com":        true,
		"api.github.com":        true,
		"github.com":            true,
	}
	for _, d := range domains {
		if !expected[d] {
			t.Errorf("unexpected domain: %s", d)
		}
		delete(expected, d)
	}
	for d := range expected {
		t.Errorf("missing expected domain: %s", d)
	}
}

func TestDeriveEgressDomains_Empty(t *testing.T) {
	opts := &initOptions{
		ModelProvider: "ollama",
		EnvVars:       map[string]string{},
	}
	domains := deriveEgressDomains(opts, nil)
	if len(domains) != 0 {
		t.Errorf("expected empty domains for ollama with no tools/channels, got %v", domains)
	}
}

func TestDeriveEgressDomains_Keenable(t *testing.T) {
	opts := &initOptions{
		ModelProvider: "openai",
		BuiltinTools:  []string{"web_search"},
		EnvVars:       map[string]string{"WEB_SEARCH_PROVIDER": "keenable"},
	}
	got := deriveEgressDomains(opts, nil)

	want := map[string]bool{
		"api.openai.com":  true,
		"api.keenable.ai": true,
	}
	for _, d := range got {
		if !want[d] {
			t.Errorf("unexpected domain %q", d)
		}
		delete(want, d)
	}
	for d := range want {
		t.Errorf("missing expected domain %q", d)
	}
	for _, bad := range []string{"api.tavily.com", "api.perplexity.ai"} {
		for _, d := range got {
			if d == bad {
				t.Errorf("Keenable provider must not add %q", bad)
			}
		}
	}
}

// TestDeriveEgressDomains_AuthProviderHostsMerged confirms the wizard
// re-order invariant: a chosen Auth provider contributes its required
// hosts (STS for aws_sigv4, AAD authority for azure_ad, etc.) to the
// same egress list a user reviews in the Egress step. Pins the contract
// that the operator never has to add auth hosts manually after the wizard.
// TestDeriveEgressDomains_BedrockHost pins the #205 review fix: a scaffolded
// Bedrock agent must get bedrock-runtime.<region>.amazonaws.com in its egress
// allowlist (the host is region-derived, so it can't be in the static
// providerDomains map). Without it, `forge run` blocks the agent's own
// Converse calls when any channel/tool pushes egress into allowlist mode.
func TestDeriveEgressDomains_BedrockHost(t *testing.T) {
	opts := &initOptions{
		ModelProvider: "bedrock",
		AWSRegion:     "ap-south-1",
		EnvVars:       map[string]string{},
	}
	got := deriveEgressDomains(opts, nil)
	found := false
	for _, d := range got {
		if d == "bedrock-runtime.ap-south-1.amazonaws.com" {
			found = true
		}
	}
	if !found {
		t.Errorf("expected bedrock-runtime.ap-south-1.amazonaws.com in egress domains, got %v", got)
	}
}

func TestDeriveEgressDomains_AuthProviderHostsMerged(t *testing.T) {
	cases := []struct {
		name string
		mode string
		set  map[string]any
		want []string
	}{
		{
			name: "aws_sigv4 us-east-1",
			mode: "aws_sigv4",
			set:  map[string]any{"region": "us-east-1"},
			want: []string{"sts.us-east-1.amazonaws.com"},
		},
		{
			name: "aws_sigv4 eu-west-2",
			mode: "aws_sigv4",
			set:  map[string]any{"region": "eu-west-2"},
			want: []string{"sts.eu-west-2.amazonaws.com"},
		},
		{
			name: "gcp_iap",
			mode: "gcp_iap",
			set:  map[string]any{"audience": "/projects/x/global/backendServices/y"},
			want: []string{"www.gstatic.com"},
		},
		{
			name: "azure_ad claim",
			mode: "azure_ad",
			set:  map[string]any{"audience": "api://forge", "tenant_id": "abc"},
			want: []string{"login.microsoftonline.com"},
		},
		{
			name: "azure_ad graph mode adds graph host",
			mode: "azure_ad",
			set:  map[string]any{"audience": "api://forge", "tenant_id": "abc", "groups_mode": "graph"},
			want: []string{"graph.microsoft.com", "login.microsoftonline.com"},
		},
		{
			name: "oidc issuer host",
			mode: "oidc",
			set:  map[string]any{"issuer": "https://login.example.com", "audience": "api://forge"},
			want: []string{"login.example.com"},
		},
		{
			name: "none → no auth hosts added",
			mode: "none",
			set:  nil,
			want: nil,
		},
		{
			name: "custom → no auth hosts added",
			mode: "custom",
			set:  nil,
			want: nil,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			opts := &initOptions{
				ModelProvider: "ollama", // no provider hosts → exposes only auth hosts
				EnvVars:       map[string]string{},
				AuthMode:      tc.mode,
				AuthSettings:  tc.set,
			}
			got := deriveEgressDomains(opts, nil)
			if len(got) != len(tc.want) {
				t.Fatalf("len(got) = %d (%v), want %d (%v)", len(got), got, len(tc.want), tc.want)
			}
			for i, d := range tc.want {
				if got[i] != d {
					t.Errorf("got[%d] = %q, want %q (full got: %v)", i, got[i], d, got)
				}
			}
		})
	}
}

// TestDeriveEgressDomains_AuthHostsMergeNotOverwrite confirms auth hosts
// coexist with provider/channel/skill hosts — the auth pass is additive,
// not exclusive.
func TestDeriveEgressDomains_AuthHostsMergeNotOverwrite(t *testing.T) {
	opts := &initOptions{
		ModelProvider: "openai",
		Channels:      []string{"slack"},
		EnvVars:       map[string]string{},
		AuthMode:      "aws_sigv4",
		AuthSettings:  map[string]any{"region": "us-east-1"},
	}
	got := deriveEgressDomains(opts, nil)
	have := map[string]bool{}
	for _, d := range got {
		have[d] = true
	}
	for _, want := range []string{
		"api.openai.com",              // model provider
		"slack.com",                   // channel
		"sts.us-east-1.amazonaws.com", // auth
	} {
		if !have[want] {
			t.Errorf("missing %q in merged egress list: %v", want, got)
		}
	}
}

func TestBuildEnvVars(t *testing.T) {
	opts := &initOptions{
		ModelProvider: "openai",
		BuiltinTools:  []string{"web_search"},
		Skills:        []string{"github"},
		EnvVars:       map[string]string{"OPENAI_API_KEY": "sk-test", "GH_TOKEN": "ghp-test"},
	}
	vars := buildEnvVars(opts)

	found := make(map[string]bool)
	for _, v := range vars {
		found[v.Key] = true
	}
	if !found["OPENAI_API_KEY"] {
		t.Error("missing OPENAI_API_KEY")
	}
	if !found["TAVILY_API_KEY"] {
		t.Error("missing TAVILY_API_KEY")
	}
	if !found["GH_TOKEN"] {
		t.Error("missing GH_TOKEN")
	}
}

func TestBuildEnvVars_KeenableKeyless(t *testing.T) {
	opts := &initOptions{
		ModelProvider: "openai",
		BuiltinTools:  []string{"web_search"},
		EnvVars:       map[string]string{"OPENAI_API_KEY": "sk-test", "WEB_SEARCH_PROVIDER": "keenable"},
	}
	vars := buildEnvVars(opts)

	found := make(map[string]string)
	for _, v := range vars {
		found[v.Key] = v.Value
	}
	if found["WEB_SEARCH_PROVIDER"] != "keenable" {
		t.Errorf("WEB_SEARCH_PROVIDER = %q, want keenable", found["WEB_SEARCH_PROVIDER"])
	}
	if _, ok := found["KEENABLE_API_KEY"]; ok {
		t.Error("keyless Keenable must not write KEENABLE_API_KEY")
	}
	if _, ok := found["TAVILY_API_KEY"]; ok {
		t.Error("Keenable must not fall back to a Tavily key placeholder")
	}
}

func TestBuildEnvVars_KeenableWithKey(t *testing.T) {
	opts := &initOptions{
		ModelProvider: "openai",
		BuiltinTools:  []string{"web_search"},
		EnvVars: map[string]string{
			"OPENAI_API_KEY": "sk-test", "WEB_SEARCH_PROVIDER": "keenable", "KEENABLE_API_KEY": "keen-test",
		},
	}
	vars := buildEnvVars(opts)

	found := make(map[string]string)
	for _, v := range vars {
		found[v.Key] = v.Value
	}
	if found["KEENABLE_API_KEY"] != "keen-test" {
		t.Errorf("KEENABLE_API_KEY = %q, want keen-test", found["KEENABLE_API_KEY"])
	}
	if found["WEB_SEARCH_PROVIDER"] != "keenable" {
		t.Errorf("WEB_SEARCH_PROVIDER = %q, want keenable", found["WEB_SEARCH_PROVIDER"])
	}
}

func TestContainsStr(t *testing.T) {
	if !containsStr([]string{"a", "b", "c"}, "b") {
		t.Error("expected true for 'b' in [a,b,c]")
	}
	if containsStr([]string{"a", "b", "c"}, "d") {
		t.Error("expected false for 'd' in [a,b,c]")
	}
}

func TestTitleCase(t *testing.T) {
	tests := []struct {
		input, expected string
	}{
		{"openai", "Openai"},
		{"anthropic", "Anthropic"},
		{"", ""},
	}
	for _, tt := range tests {
		got := titleCase(tt.input)
		if got != tt.expected {
			t.Errorf("titleCase(%q) = %q, want %q", tt.input, got, tt.expected)
		}
	}
}

func assertContainsTemplate(t *testing.T, files []fileToRender, templatePath string) {
	t.Helper()
	for _, f := range files {
		if f.TemplatePath == templatePath {
			return
		}
	}
	t.Errorf("expected file manifest to contain template %q", templatePath)
}

func TestBuildTemplateData_DefaultModels(t *testing.T) {
	tests := []struct {
		provider      string
		expectedModel string
	}{
		// These mirror catalog.Provider.DefaultModel, which
		// defaultModelNameForProvider now reads from. gpt-5.4 retired from
		// Codex ChatGPT sign-in on 2026-08-31.
		{"openai", "gpt-5.6-terra"},
		{"anthropic", "claude-sonnet-4-20250514"},
		{"bedrock", "us.anthropic.claude-sonnet-4-20250514-v1:0"},
		{"gemini", "gemini-3.8-flash"},
		{"ollama", "llama3"},
	}

	for _, tt := range tests {
		t.Run(tt.provider, func(t *testing.T) {
			opts := &initOptions{
				Name:          "test",
				AgentID:       "test",
				Framework:     "forge",
				ModelProvider: tt.provider,
				EnvVars:       map[string]string{},
			}
			data := buildTemplateData(opts)
			if data.ModelName != tt.expectedModel {
				t.Errorf("model: got %q, want %q", data.ModelName, tt.expectedModel)
			}
		})
	}
}

// buildTemplateData gates model.image_generation on BOTH the opt-in and the
// provider+model capability (runtime.ModelSupportsImageGen) — a defensive net
// so neither UI can scaffold a meaningless flag.
func TestBuildTemplateData_ImageGeneration(t *testing.T) {
	tests := []struct {
		name        string
		provider    string
		customModel string
		optIn       bool
		want        bool
	}{
		{"openai-responses opt-in", "openai-responses", "", true, true},
		{"openai-responses no opt-in", "openai-responses", "", false, false},
		{"gemini image model opt-in", "gemini", "gemini-3-pro-image", true, true},
		{"gemini non-image model opt-in gated off", "gemini", "gemini-3.8-flash", true, false},
		{"anthropic opt-in gated off", "anthropic", "", true, false},
		{"openai chat opt-in gated off", "openai", "", true, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			opts := &initOptions{
				Name:            "test",
				AgentID:         "test",
				Framework:       "forge",
				ModelProvider:   tt.provider,
				CustomModel:     tt.customModel,
				ImageGeneration: tt.optIn,
				EnvVars:         map[string]string{},
			}
			data := buildTemplateData(opts)
			if data.ImageGeneration != tt.want {
				t.Errorf("ImageGeneration: got %v, want %v (provider=%q model=%q)", data.ImageGeneration, tt.want, tt.provider, data.ModelName)
			}
		})
	}
}

// The forge.yaml template emits model.image_generation only when the gated
// flag is set — present for an opted-in image-capable model, absent otherwise.
func TestForgeYAMLTemplate_ImageGeneration(t *testing.T) {
	tmplContent, err := templates.GetInitTemplate("forge.yaml.tmpl")
	if err != nil {
		t.Fatalf("GetInitTemplate: %v", err)
	}
	tmpl, err := template.New("forge.yaml.tmpl").Funcs(initTemplateFuncs).Parse(tmplContent)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	render := func(opts *initOptions) string {
		var out strings.Builder
		if err := tmpl.Execute(&out, buildTemplateData(opts)); err != nil {
			t.Fatalf("execute: %v", err)
		}
		return out.String()
	}

	on := render(&initOptions{Name: "t", AgentID: "t", Framework: "forge", ModelProvider: "openai-responses", ImageGeneration: true, EnvVars: map[string]string{}})
	if !strings.Contains(on, "image_generation: true") {
		t.Errorf("opted-in image-capable model should emit image_generation: true\n%s", on)
	}

	off := render(&initOptions{Name: "t", AgentID: "t", Framework: "forge", ModelProvider: "anthropic", ImageGeneration: true, EnvVars: map[string]string{}})
	if strings.Contains(off, "image_generation") {
		t.Errorf("non-capable model must NOT emit image_generation (gated off)\n%s", off)
	}
}

func TestCollectNonInteractive_GeminiProvider(t *testing.T) {
	opts := &initOptions{
		Name:          "test",
		ModelProvider: "gemini",
		APIKey:        "gem-key",
		EnvVars:       map[string]string{},
	}
	err := collectNonInteractive(opts)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if opts.EnvVars["GEMINI_API_KEY"] != "gem-key" {
		t.Errorf("expected GEMINI_API_KEY=gem-key, got %q", opts.EnvVars["GEMINI_API_KEY"])
	}
}

func TestCollectNonInteractive_BedrockRequiresRegion(t *testing.T) {
	t.Run("missing region errors", func(t *testing.T) {
		opts := &initOptions{
			Name:          "test",
			AgentID:       "test",
			Framework:     "forge",
			ModelProvider: "bedrock",
			EnvVars:       map[string]string{},
		}
		err := collectNonInteractive(opts)
		if err == nil || !strings.Contains(err.Error(), "aws-region") {
			t.Fatalf("expected an aws-region error, got %v", err)
		}
	})

	t.Run("region present is accepted", func(t *testing.T) {
		opts := &initOptions{
			Name:          "test",
			AgentID:       "test",
			Framework:     "forge",
			ModelProvider: "bedrock",
			AWSRegion:     "us-east-1",
			EnvVars:       map[string]string{},
		}
		if err := collectNonInteractive(opts); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
	})
}

func TestScaffold_Bedrock(t *testing.T) {
	tmpDir := t.TempDir()
	origDir, _ := os.Getwd()
	if err := os.Chdir(tmpDir); err != nil {
		t.Fatalf("chdir: %v", err)
	}
	defer func() { _ = os.Chdir(origDir) }()

	opts := &initOptions{
		Name:           "Bedrock Agent",
		AgentID:        "bedrock-agent",
		Framework:      "forge",
		ModelProvider:  "bedrock",
		AWSRegion:      "us-east-1",
		EnvVars:        map[string]string{},
		NonInteractive: true,
	}
	if err := scaffold(opts); err != nil {
		t.Fatalf("scaffold error: %v", err)
	}

	cfg, err := config.LoadForgeConfig(filepath.Join("bedrock-agent", "forge.yaml"))
	if err != nil {
		t.Fatalf("LoadForgeConfig error: %v", err)
	}
	if cfg.Model.Provider != "bedrock" {
		t.Errorf("provider = %q; want bedrock", cfg.Model.Provider)
	}
	if cfg.Model.AWSRegion != "us-east-1" {
		t.Errorf("aws_region = %q; want us-east-1", cfg.Model.AWSRegion)
	}
	if cfg.Model.Name != "us.anthropic.claude-sonnet-4-20250514-v1:0" {
		t.Errorf("name = %q; want the bedrock default model", cfg.Model.Name)
	}
}

func TestBuildEnvVars_Gemini(t *testing.T) {
	opts := &initOptions{
		ModelProvider: "gemini",
		EnvVars:       map[string]string{"GEMINI_API_KEY": "gem-test"},
	}
	vars := buildEnvVars(opts)

	found := false
	for _, v := range vars {
		if v.Key == "GEMINI_API_KEY" && v.Value == "gem-test" {
			found = true
		}
	}
	if !found {
		t.Error("missing GEMINI_API_KEY in env vars")
	}
}

func TestScaffold_ForceOverwrite(t *testing.T) {
	tmpDir := t.TempDir()
	origDir, _ := os.Getwd()
	if err := os.Chdir(tmpDir); err != nil {
		t.Fatalf("chdir: %v", err)
	}
	defer func() { _ = os.Chdir(origDir) }()

	// Create existing directory
	_ = os.MkdirAll("force-test", 0o755)

	opts := &initOptions{
		Name:           "force-test",
		AgentID:        "force-test",
		Framework:      "forge",
		ModelProvider:  "openai",
		EnvVars:        map[string]string{},
		NonInteractive: true,
		Force:          true,
	}

	err := scaffold(opts)
	if err != nil {
		t.Fatalf("scaffold with --force should succeed: %v", err)
	}
}

func TestScaffold_ExistingDirBlocked(t *testing.T) {
	tmpDir := t.TempDir()
	origDir, _ := os.Getwd()
	if err := os.Chdir(tmpDir); err != nil {
		t.Fatalf("chdir: %v", err)
	}
	defer func() { _ = os.Chdir(origDir) }()

	// Create existing directory
	_ = os.MkdirAll("blocked-test", 0o755)

	opts := &initOptions{
		Name:           "blocked-test",
		AgentID:        "blocked-test",
		Framework:      "forge",
		ModelProvider:  "openai",
		EnvVars:        map[string]string{},
		NonInteractive: true,
		Force:          false,
	}

	err := scaffold(opts)
	if err == nil {
		t.Fatal("expected error when directory exists without --force")
	}
	if !strings.Contains(err.Error(), "already exists") {
		t.Errorf("expected 'already exists' error, got: %v", err)
	}
}

func TestIsSecretKey(t *testing.T) {
	tests := []struct {
		key    string
		secret bool
	}{
		{"OPENAI_API_KEY", true},
		{"ANTHROPIC_API_KEY", true},
		{"GEMINI_API_KEY", true},
		{"MODEL_API_KEY", true},
		{"TAVILY_API_KEY", true},
		{"PERPLEXITY_API_KEY", true},
		{"TELEGRAM_BOT_TOKEN", true},
		{"SLACK_APP_TOKEN", true},
		{"SLACK_BOT_TOKEN", true},
		{"GITHUB_TOKEN", true},
		{"MY_SECRET", true},
		{"OLLAMA_HOST", false},
		{"MODEL_BASE_URL", false},
		{"WEB_SEARCH_PROVIDER", false},
		{"SOME_CONFIG", false},
	}

	for _, tt := range tests {
		t.Run(tt.key, func(t *testing.T) {
			got := isSecretKey(tt.key)
			if got != tt.secret {
				t.Errorf("isSecretKey(%q) = %v, want %v", tt.key, got, tt.secret)
			}
		})
	}
}

func TestSplitEnvVars(t *testing.T) {
	vars := []envVarEntry{
		{Key: "OPENAI_API_KEY", Value: "sk-real-key", Comment: "OpenAI API key"},
		{Key: "OLLAMA_HOST", Value: "http://localhost:11434", Comment: "Ollama host"},
		{Key: "TELEGRAM_BOT_TOKEN", Value: "123:ABC", Comment: "Telegram bot token"},
		{Key: "GEMINI_API_KEY", Value: "your-api-key-here", Comment: "Gemini API key"},
		{Key: "MODEL_BASE_URL", Value: "http://example.com", Comment: "Custom model endpoint URL"},
		{Key: "TAVILY_API_KEY", Value: "", Comment: "Tavily API key"},
	}

	secrets, config := splitEnvVars(vars)

	if len(secrets) != 2 {
		t.Fatalf("expected 2 secrets, got %d: %+v", len(secrets), secrets)
	}
	if secrets[0].Key != "OPENAI_API_KEY" {
		t.Errorf("expected first secret key OPENAI_API_KEY, got %s", secrets[0].Key)
	}
	if secrets[1].Key != "TELEGRAM_BOT_TOKEN" {
		t.Errorf("expected second secret key TELEGRAM_BOT_TOKEN, got %s", secrets[1].Key)
	}

	if len(config) != 4 {
		t.Fatalf("expected 4 config vars, got %d: %+v", len(config), config)
	}
}

func TestSplitEnvVars_NoSecrets(t *testing.T) {
	vars := []envVarEntry{
		{Key: "OLLAMA_HOST", Value: "http://localhost:11434"},
		{Key: "WEB_SEARCH_PROVIDER", Value: "tavily"},
	}

	secrets, config := splitEnvVars(vars)

	if len(secrets) != 0 {
		t.Fatalf("expected 0 secrets, got %d", len(secrets))
	}
	if len(config) != 2 {
		t.Fatalf("expected 2 config vars, got %d", len(config))
	}
}

func TestSplitEnvVars_AllPlaceholders(t *testing.T) {
	vars := []envVarEntry{
		{Key: "OPENAI_API_KEY", Value: "your-api-key-here"},
		{Key: "TAVILY_API_KEY", Value: "your-tavily-key-here"},
		{Key: "PERPLEXITY_API_KEY", Value: "your-perplexity-key-here"},
	}

	secrets, config := splitEnvVars(vars)

	if len(secrets) != 0 {
		t.Fatalf("expected 0 secrets (all placeholders), got %d", len(secrets))
	}
	if len(config) != 3 {
		t.Fatalf("expected 3 config vars, got %d", len(config))
	}
}

func writeTempFile(t *testing.T, name, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("writing temp file: %v", err)
	}
	return path
}

// TestMergeBuiltinTools pins the three paths the #263 review called out:
// a --tools flag merges with the wizard's web_search selection instead of
// being clobbered, empties are dropped, and duplicates are deduped.
func TestMergeBuiltinTools(t *testing.T) {
	cases := []struct {
		name       string
		flag       []string
		fromWizard []string
		want       []string
	}{
		{"flag+skip (wizard records nothing)", []string{"http_request"}, nil, []string{"http_request"}},
		{"flag+provider (must not clobber the flag)", []string{"http_request"}, []string{"web_search"}, []string{"http_request", "web_search"}},
		{"no-flag+provider", nil, []string{"web_search"}, []string{"web_search"}},
		{"dedupe overlap", []string{"web_search", "http_request"}, []string{"web_search"}, []string{"web_search", "http_request"}},
		{"drops empties", []string{"", "http_request"}, []string{""}, []string{"http_request"}},
		{"both empty", nil, nil, []string{}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := mergeBuiltinTools(tc.flag, tc.fromWizard)
			if len(got) != len(tc.want) {
				t.Fatalf("got %v, want %v", got, tc.want)
			}
			for i := range tc.want {
				if got[i] != tc.want[i] {
					t.Fatalf("got %v, want %v (order matters)", got, tc.want)
				}
			}
		})
	}
}
