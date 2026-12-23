// Author: xiaolicheng
package main

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/xiao1icheng/persona-lark-studio/internal/config"
)

func TestRunInitNonInteractiveSingleBotAndNoPlaintextSecret(t *testing.T) {
	tmp := t.TempDir()
	secretSentinel := "INIT_TEST_SECRET_NEVER_LEAK_9981"
	t.Setenv("TEST_CMD_BOT_SECRET", secretSentinel)

	var out bytes.Buffer
	err := runInitWithIO(context.Background(), []string{
		"--home", tmp,
		"--non-interactive",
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
	if strings.Contains(out.String(), secretSentinel) {
		t.Fatal("secret leaked into init stdout!")
	}
	cfgRaw, err := os.ReadFile(filepath.Join(tmp, "config.json"))
	if err != nil {
		t.Fatalf("config.json not written: %v", err)
	}
	if strings.Contains(string(cfgRaw), secretSentinel) {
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
}

func TestRunInitInteractiveAndAdversarialValidation(t *testing.T) {
	// 1. Interactive stdin wizard (single bot, skip service & card)
	tmp := t.TempDir()
	secretSentinel := "INTERACTIVE_SECRET_776655"
	stdin := strings.Join([]string{
		"feishu.cn",          // domain
		"cli_interactive_01", // command bot app id
		secretSentinel,       // command bot secret
		"ou_interactive_01",  // owner open id
		"",                   // digest bot app id (skip -> single bot)
		"n",                  // install service
		"n",                  // send test card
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
