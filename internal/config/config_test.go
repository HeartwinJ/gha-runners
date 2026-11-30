package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const pem = "-----BEGIN RSA PRIVATE KEY-----\nabc\n-----END RSA PRIVATE KEY-----\n"

func setValid(t *testing.T) {
	t.Helper()
	t.Setenv("GHA_RUNNERS_ENV_FILE", filepath.Join(t.TempDir(), "none.env"))
	t.Setenv("GHA_RUNNERS_GITHUB_URL", "https://github.com/my-org/")
	t.Setenv("GHA_RUNNERS_GITHUB_APP_CLIENT_ID", "Iv23liexample")
	t.Setenv("GHA_RUNNERS_GITHUB_APP_INSTALLATION_ID", "12345")
	t.Setenv("GHA_RUNNERS_GITHUB_APP_PRIVATE_KEY", pem)
	t.Setenv("GHA_RUNNERS_UI_PASSWORD", "correct horse battery")
}

func TestDefaults(t *testing.T) {
	setValid(t)
	c, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if c.GitHubURL != "https://github.com/my-org" || c.MaxRunners != 2 || c.Memory != 7<<30 || c.Shm != 2<<30 || c.CPUs != 2 {
		t.Fatalf("unexpected defaults: %+v", c)
	}
	if strings.Join(c.Labels, ",") != "self-hosted,Linux,ARM64" || c.Runtime != "sysbox-runc" || !c.SelfTest {
		t.Fatalf("unexpected defaults: %+v", c)
	}
	if len(c.RunnerEnv) != 0 {
		t.Fatalf("runner env should be empty: %v", c.RunnerEnv)
	}
}

func TestSecretFileAndRunnerEnv(t *testing.T) {
	setValid(t)
	t.Setenv("GHA_RUNNERS_GITHUB_APP_PRIVATE_KEY", "")
	f := filepath.Join(t.TempDir(), "key.pem")
	if err := os.WriteFile(f, []byte(pem), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GHA_RUNNERS_GITHUB_APP_PRIVATE_KEY_FILE", f)
	t.Setenv("GHA_RUNNERS_CACHE_URL", "http://gha-cache:3000/")
	t.Setenv("GHA_RUNNERS_LABELS", " self-hosted , linux,,ARM64 ")
	c, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(c.AppPrivateKey, "PRIVATE KEY") {
		t.Fatal("key not read from file")
	}
	if len(c.RunnerEnv) != 1 || c.RunnerEnv[0] != "GHA_RUNNERS_CACHE_URL=http://gha-cache:3000/" {
		t.Fatalf("runner env: %v", c.RunnerEnv)
	}
	if strings.Join(c.Labels, ",") != "self-hosted,linux,ARM64" {
		t.Fatalf("labels: %v", c.Labels)
	}
}

func TestValidation(t *testing.T) {
	setValid(t)
	t.Setenv("GHA_RUNNERS_GITHUB_URL", "github.com/my-org")
	t.Setenv("GHA_RUNNERS_UI_PASSWORD", "short")
	t.Setenv("GHA_RUNNERS_RUNNER_MEMORY", "lots")
	_, err := Load()
	if err == nil {
		t.Fatal("expected errors")
	}
	for _, want := range []string{"GITHUB_URL", "UI_PASSWORD", "RUNNER_MEMORY"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error does not mention %s: %v", want, err)
		}
	}
}

func TestPrivateKeyEscapedNewlines(t *testing.T) {
	setValid(t)
	t.Setenv("GHA_RUNNERS_GITHUB_APP_PRIVATE_KEY", strings.ReplaceAll(pem, "\n", `\n`))
	c, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if c.AppPrivateKey != strings.TrimSpace(pem) {
		t.Fatalf("escaped newlines not restored: %q", c.AppPrivateKey)
	}
}

func TestEnvFilePrecedence(t *testing.T) {
	setValid(t)
	f := filepath.Join(t.TempDir(), "gha-runners.env")
	body := "# comment\nexport GHA_RUNNERS_MAX_RUNNERS=3\nGHA_RUNNERS_SCALE_SET_NAME=\"from-file\"\nGHA_RUNNERS_LABELS=from,file\nOTHER=x\n"
	if err := os.WriteFile(f, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GHA_RUNNERS_ENV_FILE", f)
	t.Setenv("GHA_RUNNERS_LABELS", "from-env")
	t.Setenv("GHA_RUNNERS_SCALE_SET_NAME", "") // empty environment value falls through to the file
	c, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if c.MaxRunners != 3 || c.ScaleSetName != "from-file" || strings.Join(c.Labels, ",") != "from-env" {
		t.Fatalf("precedence wrong: max=%d name=%q labels=%v", c.MaxRunners, c.ScaleSetName, c.Labels)
	}
}
