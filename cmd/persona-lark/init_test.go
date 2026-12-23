// Author: xiaolicheng
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/xiao1icheng/persona-lark/internal/config"
)

func TestRunInitNonInteractiveSingleBotAndNoPlaintextSecret(t *testing.T) {
	tmp := t.TempDir()
	secretSentinel := "INIT_TEST_SECRET_NEVER_LEAK_9981"
	modelKeySentinel := "MODEL_KEY_SECRET_NEVER_LEAK_4421"
	t.Setenv("TEST_CMD_BOT_SECRET", secretSentinel)
	t.Setenv("TEST_MODEL_API_KEY", modelKeySentinel)

	var out bytes.Buffer
	err := runInitWithIO(context.Background(), []string{
		"--home", tmp,
		"--non-interactive",
		"--exec-mode", "standalone",
		"--primary-provider", "claude",
		"--model-api-key-env", "TEST_MODEL_API_KEY",
		"--role-preset", "high",
		"--domain", "larksuite.com",
		"--app-id", "cli_init_cmd_01",
		"--app-secret-env", "TEST_CMD_BOT_SECRET",
		"--owner-open-id", "ou_init_owner_01",
		"--skip-verify",
		"--skip-cli-sync",
	}, strings.NewReader(""), &out)
	if err != nil {
		t.Fatalf("runInitWithIO single-bot failed: %v\noutput:\n%s", err, out.String())
	}
	if strings.Contains(out.String(), secretSentinel) || strings.Contains(out.String(), modelKeySentinel) {
		t.Fatal("secret leaked into init stdout!")
	}
	cfgRaw, err := os.ReadFile(filepath.Join(tmp, "config.json"))
	if err != nil {
		t.Fatalf("config.json not written: %v", err)
	}
	if strings.Contains(string(cfgRaw), secretSentinel) || strings.Contains(string(cfgRaw), modelKeySentinel) {
		t.Fatal("secret leaked in plaintext config.json!")
	}
	cfg, err := config.Load(tmp)
	if err != nil {
		t.Fatalf("config.Load failed: %v", err)
	}
	if !cfg.CommandBot.Enabled || cfg.CommandBot.AppID != "cli_init_cmd_01" {
		t.Fatalf("unexpected command_bot config: %+v", cfg.CommandBot)
	}
	if cfg.DigestBot.Enabled {
		t.Fatalf("single-bot mode should disable digest_bot, got %+v", cfg.DigestBot)
	}
	if cfg.OwnerOpenID != "ou_init_owner_01" {
		t.Fatalf("unexpected owner_open_id: %q", cfg.OwnerOpenID)
	}
	if cfg.EffectiveExecution().Mode != "standalone" || cfg.EffectiveExecution().StandaloneProviders[0] != "claude" {
		t.Fatalf("expected standalone claude primary, got %+v", cfg.EffectiveExecution())
	}
	if len(cfg.EffectiveWorkRoles()) != 13 {
		t.Fatalf("expected high preset 13 work roles, got %d", len(cfg.EffectiveWorkRoles()))
	}
}

func TestRunInitInteractiveAndAdversarialValidation(t *testing.T) {
	// 1. 4-step interactive stdin wizard (model setup + single bot, skip service & card)
	tmp := t.TempDir()
	secretSentinel := "INTERACTIVE_SECRET_776655"
	stdin := strings.Join([]string{
		"claude",             // step 2: preferred AI model
		"",                   // step 2: optional API key (skip -> use CLI OAuth)
		"minimal",            // step 2: role preset
		"feishu.cn",          // step 3: domain
		"cli_interactive_01", // step 3: command bot app id
		secretSentinel,       // step 3: command bot secret
		"ou_interactive_01",  // step 3: owner open id
		"",                   // step 3: digest bot app id (skip -> single bot)
		"n",                  // step 4: install service
		"n",                  // step 4: send test card
	}, "\n") + "\n"

	var out bytes.Buffer
	err := runInitWithIO(context.Background(), []string{
		"--home", tmp,
		"--skip-verify",
		"--skip-cli-sync",
	}, strings.NewReader(stdin), &out)
	if err != nil {
		t.Fatalf("interactive init failed: %v\n%s", err, out.String())
	}
	cfg, err := config.Load(tmp)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.CommandBot.Domain != "feishu.cn" || cfg.CommandBot.AppID != "cli_interactive_01" || cfg.DigestBot.Enabled {
		t.Fatalf("unexpected interactive config: %+v", cfg)
	}
	if cfg.EffectiveExecution().StandaloneProviders[0] != "claude" || len(cfg.EffectiveWorkRoles()) != 2 {
		t.Fatalf("expected claude primary + minimal 2 roles, got exec=%+v roles=%d", cfg.EffectiveExecution(), len(cfg.EffectiveWorkRoles()))
	}
	if !strings.Contains(out.String(), "applink.feishu.cn/client/web_url/open") {
		t.Fatalf("expected Feishu sidebar AppLink in init output:\n%s", out.String())
	}
	rawCfg, _ := os.ReadFile(filepath.Join(tmp, "config.json"))
	if strings.Contains(string(rawCfg), secretSentinel) {
		t.Fatal("interactive secret leaked into config.json!")
	}

	// 2. Adversarial: duplicate Command & Digest App ID must fail
	tmpDup := t.TempDir()
	var dupOut bytes.Buffer
	err = runInitWithIO(context.Background(), []string{
		"--home", tmpDup,
		"--non-interactive",
		"--domain", "larksuite.com",
		"--app-id", "cli_same_bot",
		"--digest-app-id", "cli_same_bot",
		"--skip-verify",
		"--skip-cli-sync",
	}, strings.NewReader(""), &dupOut)
	if err == nil {
		t.Fatal("expected duplicate AppID error, got nil")
	}

	// 3. Adversarial: invalid domain must fail
	tmpDom := t.TempDir()
	var domOut bytes.Buffer
	err = runInitWithIO(context.Background(), []string{
		"--home", tmpDom,
		"--non-interactive",
		"--domain", "evil.example.com",
		"--app-id", "cli_valid",
		"--skip-verify",
		"--skip-cli-sync",
	}, strings.NewReader(""), &domOut)
	if err == nil {
		t.Fatal("expected invalid domain error, got nil")
	}
}

func TestSetupModelAndSetupSidebarEndToEndAndAdversarial(t *testing.T) {
	tmp := t.TempDir()
	glmSecret := "GLM_TEST_SECRET_NEVER_PRINT_8821"
	t.Setenv("TEST_GLM_KEY", glmSecret)

	// 1. setup-model configures GLM API key, primary provider, and +1 dev scaling
	var mOut bytes.Buffer
	err := runSetupModelWithIO(context.Background(), []string{
		"--home", tmp,
		"--exec-mode", "standalone",
		"--primary-provider", "glm",
		"--provider", "glm",
		"--api-key-env", "TEST_GLM_KEY",
		"--scale-role", "dev",
		"--add-template", "qa",
		"--json",
	}, &mOut)
	if err != nil {
		t.Fatalf("setup-model failed: %v\n%s", err, mOut.String())
	}
	if strings.Contains(mOut.String(), glmSecret) {
		t.Fatal("GLM secret leaked into setup-model output!")
	}
	cfgRaw, _ := os.ReadFile(filepath.Join(tmp, "config.json"))
	if strings.Contains(string(cfgRaw), glmSecret) {
		t.Fatal("GLM secret leaked into config.json!")
	}
	var rep ModelSetupReport
	if err := json.Unmarshal(mOut.Bytes(), &rep); err != nil {
		t.Fatalf("invalid JSON from setup-model: %v", err)
	}
	if rep.PrimaryProvider != "glm" || rep.WorkRolesCount != 11 {
		t.Fatalf("expected primary=glm and 11 roles (9+dev5+qa), got %+v", rep)
	}

	// Adversarial: empty env var for API key must fail
	var badOut bytes.Buffer
	if err := runSetupModelWithIO(context.Background(), []string{
		"--home", tmp,
		"--provider", "glm",
		"--api-key-env", "NON_EXISTENT_ENV_VAR_XYZ",
	}, &badOut); err == nil {
		t.Fatal("expected error for empty API key env var")
	}

	// 2. setup-sidebar discovers dynamic non-18660 Persona Hub port from hub.json
	hubSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/health" {
			_, _ = w.Write([]byte(`{"ok":true}`))
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer hubSrv.Close()
	u, _ := url.Parse(hubSrv.URL)

	pHome := t.TempDir()
	hubJSON, _ := json.Marshal(map[string]any{"listen": ":" + u.Port(), "token": "tok"})
	_ = os.WriteFile(filepath.Join(pHome, "hub.json"), hubJSON, 0o600)

	cfg, err := config.Load(tmp)
	if err != nil {
		t.Fatal(err)
	}
	cfg.PersonaHome = pHome
	cfg.PersonaURL = "http://127.0.0.1:18660" // deliberately stale default
	if _, err := config.Save(cfg); err != nil {
		t.Fatal(err)
	}

	var sbOut bytes.Buffer
	err = runSetupSidebarWithIO(context.Background(), []string{
		"--home", tmp,
		"--status",
		"--json",
	}, &sbOut)
	if err != nil {
		t.Fatalf("setup-sidebar failed: %v", err)
	}
	var sbRep SidebarSetupReport
	if err := json.Unmarshal(sbOut.Bytes(), &sbRep); err != nil {
		t.Fatalf("invalid setup-sidebar JSON: %v", err)
	}
	if !sbRep.HubOnline || sbRep.HubURL != "http://127.0.0.1:"+u.Port() || sbRep.HubSource != "hub.json" {
		t.Fatalf("expected dynamic Hub on port %s, got %+v", u.Port(), sbRep)
	}
	if !strings.Contains(sbRep.LarkSidebarAppLink, u.Port()) {
		t.Fatalf("expected Lark sidebar AppLink to carry dynamic port %s: %s", u.Port(), sbRep.LarkSidebarAppLink)
	}
}
