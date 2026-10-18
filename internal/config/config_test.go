package config

import (
	"os"
	"strings"
	"testing"
)

func TestLLMTaskMaxCompletionTokensFromEnv(t *testing.T) {
	t.Setenv("LLM_MAX_COMPLETION_TOKENS_REPLY", "500")
	t.Setenv("LLM_MAX_COMPLETION_TOKENS_TOPIC", "900")
	t.Setenv("LLM_MAX_COMPLETION_TOKENS_PROFILE", "700")
	got := llmTaskMaxCompletionTokens()
	if got["generate_chat_reply"] != 500 {
		t.Fatalf("reply tokens: got %d", got["generate_chat_reply"])
	}
	if got["classify_message_topic"] != 900 {
		t.Fatalf("classify tokens: got %d", got["classify_message_topic"])
	}
	if got["update_chat_topic"] != 900 {
		t.Fatalf("topic update tokens: got %d", got["update_chat_topic"])
	}
	if got["update_participant_profile"] != 700 {
		t.Fatalf("profile update tokens: got %d", got["update_participant_profile"])
	}
}

func TestLLMRetryBackoffMultiplierFromEnv(t *testing.T) {
	t.Setenv("LLM_RETRY_BACKOFF_MULTIPLIER", "3.5")
	if got := llmRetryBackoffMultiplier(); got != 3.5 {
		t.Fatalf("expected 3.5, got %v", got)
	}
	t.Setenv("LLM_RETRY_BACKOFF_MULTIPLIER", "0.5")
	if got := llmRetryBackoffMultiplier(); got != 2 {
		t.Fatalf("expected fallback 2 for invalid value, got %v", got)
	}
}

func TestAppDebugFromEnv(t *testing.T) {
	for _, tc := range []struct {
		value string
		want  bool
	}{
		{"", false},
		{"false", false},
		{"0", false},
		{"true", true},
		{"TRUE", true},
		{"1", true},
		{"yes", true},
		{"on", true},
	} {
		t.Run(tc.value, func(t *testing.T) {
			if tc.value == "" {
				t.Setenv("APP_DEBUG", "")
			} else {
				t.Setenv("APP_DEBUG", tc.value)
			}
			if got := AppDebug(); got != tc.want {
				t.Fatalf("APP_DEBUG=%q: got %v, want %v", tc.value, got, tc.want)
			}
		})
	}
}

func TestValidateRunRequiresLLMPromptsFile(t *testing.T) {
	cfg := Config{
		DBEncryptionKey: "secret",
		LLMAPIKey:       "key",
	}
	if err := cfg.ValidateRun(); err == nil {
		t.Fatal("expected error when ASSISTANT_BOT_LLM_PROMPTS_FILE is missing")
	}
}

func TestLLMMaxCompletionTokensFallback(t *testing.T) {
	orig := os.Getenv("LLM_MAX_COMPLETION_TOKENS")
	defer os.Setenv("LLM_MAX_COMPLETION_TOKENS", orig)
	t.Setenv("LLM_MAX_COMPLETION_TOKENS", "-1")
	if got := llmMaxCompletionTokens(); got != 2048 {
		t.Fatalf("expected fallback 2048, got %d", got)
	}
}

func setRunEnv(t *testing.T) {
	t.Helper()
	t.Setenv("ASSISTANT_BOT_DB_KEY", "key")
	t.Setenv("LLM_API_KEY", "llm")
	t.Setenv("ASSISTANT_BOT_LLM_PROMPTS_FILE", "/prompts.yaml")
}

func TestNotifyTargetsFromEnv(t *testing.T) {
	setRunEnv(t)
	t.Setenv("ASSISTANT_BOT_NOTIFY_ADDR", ":8091")
	t.Setenv("ASSISTANT_BOT_NOTIFY_TOKEN", "token")
	t.Setenv("ASSISTANT_BOT_NOTIFY_TARGETS", `{"home": 12, "anton": 7}`)
	cfg, err := FromEnv()
	if err != nil {
		t.Fatal(err)
	}
	if err := cfg.ValidateRun(); err != nil {
		t.Fatal(err)
	}
	if cfg.NotifyTargets["home"] != "12" || cfg.NotifyTargets["anton"] != "7" || len(cfg.NotifyTargets) != 2 {
		t.Fatalf("targets = %v", cfg.NotifyTargets)
	}
	if cfg.NotifyTmpDir != "/data/tmp" || cfg.NotifyPrefix != "" || cfg.NotifyRatePerMinute != 30 {
		t.Fatalf("defaults: %+v", cfg)
	}
}

func TestNotifyValidateRun(t *testing.T) {
	for _, tc := range []struct {
		name    string
		env     map[string]string
		wantErr string
	}{
		{"disabled", map[string]string{}, ""},
		{"missing token", map[string]string{"ASSISTANT_BOT_NOTIFY_ADDR": ":8091", "ASSISTANT_BOT_NOTIFY_TARGETS": `{"home":12}`}, "ASSISTANT_BOT_NOTIFY_TOKEN"},
		{"missing targets", map[string]string{"ASSISTANT_BOT_NOTIFY_ADDR": ":8091", "ASSISTANT_BOT_NOTIFY_TOKEN": "t"}, "ASSISTANT_BOT_NOTIFY_TARGETS"},
		{"bad json", map[string]string{"ASSISTANT_BOT_NOTIFY_ADDR": ":8091", "ASSISTANT_BOT_NOTIFY_TOKEN": "t", "ASSISTANT_BOT_NOTIFY_TARGETS": `["home"]`}, "JSON object"},
		{"bad alias", map[string]string{"ASSISTANT_BOT_NOTIFY_ADDR": ":8091", "ASSISTANT_BOT_NOTIFY_TOKEN": "t", "ASSISTANT_BOT_NOTIFY_TARGETS": `{"Home":12}`}, "must match"},
		{"bad chat id", map[string]string{"ASSISTANT_BOT_NOTIFY_ADDR": ":8091", "ASSISTANT_BOT_NOTIFY_TOKEN": "t", "ASSISTANT_BOT_NOTIFY_TARGETS": `{"home":0}`}, "invalid chat id"},
		{"tmp dir inside accounts", map[string]string{"ASSISTANT_BOT_NOTIFY_ADDR": ":8091", "ASSISTANT_BOT_NOTIFY_TOKEN": "t", "ASSISTANT_BOT_NOTIFY_TARGETS": `{"home":12}`, "DC_ACCOUNTS_PATH": "/data/dc", "ASSISTANT_BOT_NOTIFY_TMP_DIR": "/data/dc/acc/blobs"}, "must not be inside"},
		{"tmp dir next to accounts", map[string]string{"ASSISTANT_BOT_NOTIFY_ADDR": ":8091", "ASSISTANT_BOT_NOTIFY_TOKEN": "t", "ASSISTANT_BOT_NOTIFY_TARGETS": `{"home":12}`, "DC_ACCOUNTS_PATH": "/data/dc", "ASSISTANT_BOT_NOTIFY_TMP_DIR": "/data/dc-tmp"}, ""},
		{"admin not loopback", map[string]string{"ASSISTANT_BOT_ADMIN_ADDR": "0.0.0.0:8092"}, "loopback"},
		{"admin empty uses default", map[string]string{"ASSISTANT_BOT_ADMIN_ADDR": ""}, ""},
		{"admin bad port", map[string]string{"ASSISTANT_BOT_ADMIN_ADDR": "127.0.0.1:http-admin"}, "port"},
		{"admin no port", map[string]string{"ASSISTANT_BOT_ADMIN_ADDR": "127.0.0.1"}, "ASSISTANT_BOT_ADMIN_ADDR"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setRunEnv(t)
			for k, v := range tc.env {
				t.Setenv(k, v)
			}
			cfg, err := FromEnv()
			if err != nil {
				t.Fatal(err)
			}
			err = cfg.ValidateRun()
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("err = %v, want containing %q", err, tc.wantErr)
			}
		})
	}
}

func TestAdminAddrDefault(t *testing.T) {
	t.Setenv("ASSISTANT_BOT_ADMIN_ADDR", "")
	if got := AdminAddr(); got != "127.0.0.1:8092" {
		t.Fatalf("AdminAddr() = %q", got)
	}
}
