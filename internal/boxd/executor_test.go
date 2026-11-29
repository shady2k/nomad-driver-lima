package boxd

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/shady2k/nomad-driver-lima/internal/boxd/acp"
)

// TestOpenCodeACPHandshake checks the opencode adapter against a really
// installed opencode (no prompt, so no model request): boxd's argv plus ACP
// handshake must work with a third-party agent, not just our fake.
func TestOpenCodeACPHandshake(t *testing.T) {
	bin, err := exec.LookPath("opencode")
	if err != nil {
		t.Skip("opencode is not installed on this host")
	}
	cfg := testConfig(t)
	cfg.OpenCode = bin
	// An empty HOME keeps the host's opencode profile out of the test.
	home := filepath.Join(cfg.StateDir, "homes", "opencode")
	if err := mkdirAll(home); err != nil {
		t.Fatal(err)
	}
	ex, err := buildExecutor("opencode", cfg)
	if err != nil {
		t.Fatal(err)
	}
	probe := ex.Probe(t.Context())
	if !probe.Available {
		t.Fatalf("opencode not available: %+v", probe)
	}
	sessionDir := filepath.Join(cfg.StateDir, "probe")
	argv, env, err := ex.Argv(ExecSpec{SessionID: "s-probe", Model: "opencode/big-pickle", Cwd: cfg.StateDir, SessionDir: sessionDir})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(argv, " ") != bin+" acp" {
		t.Fatalf("opencode argv = %v", argv)
	}
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Env = env
	cmd.Dir = cfg.StateDir
	client, err := acp.NewClient(cmd)
	if err != nil {
		t.Fatal(err)
	}
	if err := client.Start(); err != nil {
		t.Fatalf("start opencode: %v", err)
	}
	defer client.Shutdown(3 * time.Second)
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	if _, err := client.Initialize(ctx, "boxd-test"); err != nil {
		t.Fatalf("initialize: %v", err)
	}
	ns, err := client.NewSession(ctx, cfg.StateDir)
	if err != nil {
		t.Fatalf("session/new: %v", err)
	}
	if ns.SessionID == "" {
		t.Fatal("no session id from opencode")
	}
	// The model option of opencode carries "provider/model" as a plain string,
	// which is the shape boxd sends.
	found := false
	for _, o := range ns.ConfigOptions {
		if o.ID == "model" {
			found = true
			if !strings.Contains(o.CurrentValue, "/") {
				t.Fatalf("opencode model value %q is not provider/model", o.CurrentValue)
			}
			if id, value, ok := modelOption([]configOption{{ID: "model", CurrentValue: o.CurrentValue}}, "opencode/big-pickle"); !ok || id != "model" || value != "opencode/big-pickle" {
				t.Fatalf("model option mapping = %q %q %v", id, value, ok)
			}
		}
	}
	if !found {
		t.Fatalf("opencode exposed no model config option: %+v", ns.ConfigOptions)
	}
	if err := client.CloseSession(ctx, ns.SessionID); err != nil {
		t.Fatalf("session/close: %v", err)
	}
}

// TestClaudeExecutorArgv: the claude adapter gets its model through the ACP
// config option (session.go), not through the environment, and the secret env
// file is what decides the credential even when the daemon's own environment
// carries one.
func TestClaudeExecutorArgv(t *testing.T) {
	cfg := testConfig(t).withDefaults()
	writeSecrets(t, cfg, "claude", map[string]string{
		"env": "ANTHROPIC_BASE_URL=https://gateway.example/anthropic\nANTHROPIC_API_KEY=secret\n",
	})
	// The executor inherits the daemon's own environment: a value set here would
	// be what the assertions below read instead of the decision boxd makes.
	t.Setenv("ANTHROPIC_MODEL", "")
	t.Setenv("BOX_MODEL", "")
	t.Setenv("ANTHROPIC_BASE_URL", "https://daemon.example")
	ex, err := buildExecutor("claude", cfg)
	if err != nil {
		t.Fatalf("buildExecutor: %v", err)
	}
	argv, env, err := ex.Argv(ExecSpec{SessionID: "s-1", Model: "claude-sonnet-5-5", Cwd: cfg.StateDir, SessionDir: cfg.StateDir})
	if err != nil {
		t.Fatalf("Argv: %v", err)
	}
	if strings.Join(argv, " ") != "claude-agent-acp" {
		t.Fatalf("argv = %v, want just the adapter binary", argv)
	}
	if got := envValue(env, "ANTHROPIC_BASE_URL"); got != "https://gateway.example/anthropic" {
		t.Fatalf("ANTHROPIC_BASE_URL = %q, want the secret env file's value", got)
	}
	if got := envValue(env, "ANTHROPIC_API_KEY"); got != "secret" {
		t.Fatalf("ANTHROPIC_API_KEY = %q, want the secret", got)
	}
	if got := envValue(env, "BOX_MODEL"); got != "" {
		t.Fatalf("BOX_MODEL = %q: the adapter does not read it, the model is an ACP config option", got)
	}
	if got := envValue(env, "ANTHROPIC_MODEL"); got != "" {
		t.Fatalf("ANTHROPIC_MODEL = %q: the model is set through session/set_config_option", got)
	}
	first := strings.Split(envValue(env, "PATH"), string(os.PathListSeparator))[0]
	if first != cfg.platformBinDir() {
		t.Fatalf("PATH starts with %q, want the bundle's bin %q", first, cfg.platformBinDir())
	}
}

// fakeClaudeAdapter makes the executable a claude session starts: fakeacp with
// no arguments, which is how boxd starts an adapter that takes its model as an
// ACP config option, and the model option behaviour of one test case (see
// fakeacp's --config).
func fakeClaudeAdapter(t *testing.T, sessionDir, config string) string {
	t.Helper()
	shim := filepath.Join(t.TempDir(), "claude-agent-acp")
	script := fmt.Sprintf("#!/bin/sh\nexec %q --mode acp --session-dir %q --config %q\n", buildFake(t), sessionDir, config)
	if err := os.WriteFile(shim, []byte(script), 0o755); err != nil {
		t.Fatalf("write the fake claude adapter: %v", err)
	}
	return shim
}

// fakeAdapterPID is the process the last start of the fake adapter left, from
// the argv log it appends its own pid to.
func fakeAdapterPID(t *testing.T, dir string) int {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(dir, "fake-argv.log"))
	if err != nil {
		t.Fatalf("the fake adapter did not start: %v", err)
	}
	var last struct {
		PID int `json:"pid"`
	}
	for _, line := range strings.Split(strings.TrimSpace(string(b)), "\n") {
		if line != "" {
			_ = json.Unmarshal([]byte(line), &last)
		}
	}
	if last.PID == 0 {
		t.Fatalf("the fake adapter's argv log names no pid: %s", b)
	}
	return last.PID
}

// fakeAdapterTranscript is everything the fake adapter wrote about its ACP
// sessions: the transcript of every session it opened.
func fakeAdapterTranscript(t *testing.T, dir string) string {
	t.Helper()
	files, err := filepath.Glob(filepath.Join(dir, "*.jsonl"))
	if err != nil {
		t.Fatalf("glob the adapter's transcripts: %v", err)
	}
	var b strings.Builder
	for _, f := range files {
		data, err := os.ReadFile(f)
		if err != nil {
			t.Fatalf("read %s: %v", f, err)
		}
		b.Write(data)
	}
	return b.String()
}

// TestClaudeFailsTheTurnWhenTheModelIsNotSelected: a claude turn that asked for a
// model runs only when the adapter confirmed one. Every other answer -- no config
// option at all, none for the model, a refused one, or no confirmation -- ends
// the turn before session/prompt is sent, and the adapter process is gone. The
// adapters other than claude keep their own configuration in charge
// (TestOpenCodeACPHandshake).
func TestClaudeFailsTheTurnWhenTheModelIsNotSelected(t *testing.T) {
	cases := []struct {
		name   string
		config string // fakeacp --config
		prompt bool
		want   string // what the turn's error must name
	}{
		{"no config options", "no-options", false, "offers no model option"},
		{"no model option", "no-model", false, "offers no model option"},
		{"the adapter refuses the model", "refuse", false, "could not select model"},
		{"the adapter confirms nothing", "", false, "did not confirm a model"},
		{"the adapter confirms the model", "confirm", true, ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			cfg := testConfig(t)
			dir := filepath.Join(cfg.StateDir, "adapter")
			cfg.ClaudeACP = fakeClaudeAdapter(t, dir, c.config)
			m := newManager(t, cfg)
			s := mustSession(t, m, "claude", "claude-sonnet-5-5")
			if _, err := m.Send(s.ID, "say:hello"); err != nil {
				t.Fatalf("Send: %v", err)
			}
			tr := waitTurn(t, m, s.ID, 1)
			pid := fakeAdapterPID(t, dir)
			if c.prompt {
				if tr.State != TurnDone || tr.Text != "hello" {
					t.Fatalf("turn = %q %q (%s), want the adapter's answer", tr.State, tr.Text, tr.Error)
				}
				return
			}
			if tr.State != TurnError {
				t.Fatalf("turn = %q %q, want error", tr.State, tr.Text)
			}
			if !strings.Contains(tr.Error, c.want) {
				t.Fatalf("turn error = %q, want %q", tr.Error, c.want)
			}
			if text := fakeAdapterTranscript(t, dir); strings.Contains(text, `"type":"prompt"`) {
				t.Fatalf("session/prompt was sent although the model was not selected: %s", text)
			}
			if evs := allEvents(t, m, s.ID); !hasKind(evs, KindError) {
				t.Fatalf("events = %v, want an error event", kinds(evs))
			}
			// The adapter a failed selection started does not outlive it.
			deadline := time.Now().Add(5 * time.Second)
			for syscall.Kill(pid, 0) == nil && time.Now().Before(deadline) {
				time.Sleep(10 * time.Millisecond)
			}
			if syscall.Kill(pid, 0) == nil {
				t.Fatalf("the adapter (pid %d) is still running after the turn failed", pid)
			}
		})
	}
}

// TestClaudeProbe reads the version of a claude-agent-acp that answers --version,
// and reports the binary's absence in the bundle's terms.
func TestClaudeProbe(t *testing.T) {
	cfg := testConfig(t).withDefaults()
	bin := filepath.Join(t.TempDir(), "claude-agent-acp")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\necho 0.113.0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	cfg.ClaudeACP = bin
	ex, err := buildExecutor("claude", cfg)
	if err != nil {
		t.Fatalf("buildExecutor: %v", err)
	}
	info := ex.Probe(t.Context())
	if !info.Available || info.Version != "0.113.0" {
		t.Fatalf("probe = %+v, want the version the binary printed", info)
	}

	cfg.ClaudeACP = "claude-agent-acp-not-installed"
	ex, err = buildExecutor("claude", cfg)
	if err != nil {
		t.Fatalf("buildExecutor: %v", err)
	}
	info = ex.Probe(t.Context())
	if info.Available {
		t.Fatalf("probe reported an adapter that is not on PATH: %+v", info)
	}
	if !strings.Contains(info.Reason, "claude-agent-acp") || !strings.Contains(info.Reason, "bin/claude-agent-acp") {
		t.Fatalf("the reason does not say what is missing and where a bundle puts it: %q", info.Reason)
	}
}

// TestConfigValueOf reads the model an adapter resolved a requested one to.
func TestConfigValueOf(t *testing.T) {
	cases := []struct{ name, raw, want string }{
		{"resolved", `{"configOptions":[{"id":"mode","currentValue":"auto"},{"id":"model","currentValue":"sonnet"}]}`, "sonnet"},
		{"no such option", `{"configOptions":[{"id":"mode","currentValue":"auto"}]}`, ""},
		{"an empty answer", `{}`, ""},
		{"not JSON", `not json`, ""},
		{"nothing", ``, ""},
	}
	for _, c := range cases {
		if got := configValueOf(json.RawMessage(c.raw), "model"); got != c.want {
			t.Errorf("%s: configValueOf = %q, want %q", c.name, got, c.want)
		}
	}
}

// stopAdapter kills the process group an adapter was started in and waits for it
// to be gone. The adapter is a group leader (Setpgid), and claude-agent-acp starts
// Claude Code as its child: that child writes its own files (~/.claude.json) while
// it exits, after the ACP process itself is reaped. t.TempDir() removing the HOME
// it writes into would otherwise fail with "directory not empty".
func stopAdapter(t *testing.T, client *acp.Client, pid int) {
	t.Helper()
	client.Kill()
	<-client.Reaped()
	deadline := time.Now().Add(10 * time.Second)
	for syscall.Kill(-pid, 0) == nil {
		if time.Now().After(deadline) {
			t.Fatalf("the adapter's process group %d is still running", pid)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// TestClaudeACPHandshake checks the claude adapter against a really installed
// claude-agent-acp (no prompt, so no model request): boxd's argv plus the ACP
// handshake, the model the adapter resolves a requested model to, the permission
// modes it offers a headless session, and the session/load capability that
// docs/known-limits.md says boxd does not use yet.
func TestClaudeACPHandshake(t *testing.T) {
	bin, err := exec.LookPath("claude-agent-acp")
	if err != nil {
		t.Skip("claude-agent-acp is not installed on this host")
	}
	cfg := testConfig(t)
	cfg.ClaudeACP = bin
	// An empty HOME keeps the host's Claude Code profile out of the test.
	home := filepath.Join(cfg.StateDir, "homes", "claude")
	if err := mkdirAll(home); err != nil {
		t.Fatal(err)
	}
	ex, err := buildExecutor("claude", cfg)
	if err != nil {
		t.Fatal(err)
	}
	probe := ex.Probe(t.Context())
	if !probe.Available || probe.Version == "" {
		t.Fatalf("claude-agent-acp reports no version: %+v", probe)
	}
	argv, env, err := ex.Argv(ExecSpec{SessionID: "s-probe", Model: "claude-sonnet-5-5", Cwd: cfg.StateDir, SessionDir: filepath.Join(cfg.StateDir, "probe")})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(argv, " ") != bin {
		t.Fatalf("claude argv = %v, want just the adapter", argv)
	}
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Env = env
	cmd.Dir = cfg.StateDir
	// The adapter's own process group, as session.go starts it: the group is what
	// the test stops, children included.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	client, err := acp.NewClient(cmd)
	if err != nil {
		t.Fatal(err)
	}
	if err := client.Start(); err != nil {
		t.Fatalf("start claude-agent-acp: %v", err)
	}
	t.Cleanup(func() { stopAdapter(t, client, cmd.Process.Pid) })
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()
	raw, err := client.Initialize(ctx, "boxd-test")
	if err != nil {
		t.Fatalf("initialize: %v", err)
	}
	var init struct {
		AgentCapabilities struct {
			LoadSession bool `json:"loadSession"`
		} `json:"agentCapabilities"`
	}
	if err := json.Unmarshal(raw, &init); err != nil {
		t.Fatalf("initialize result: %v", err)
	}
	if !init.AgentCapabilities.LoadSession {
		t.Log("note: this adapter advertises no session/load; docs/known-limits.md says boxd resumes prime only")
	}
	ns, err := client.NewSession(ctx, cfg.StateDir)
	if err != nil {
		t.Fatalf("session/new: %v", err)
	}
	if ns.SessionID == "" {
		t.Fatal("no session id from claude-agent-acp")
	}
	// The model option carries the plain model id, which is the shape boxd sends,
	// and the adapter resolves a bare alias, a dated id and a gateway's spelling
	// of it to the model it lists.
	found := false
	for _, o := range ns.ConfigOptions {
		if o.ID == "model" {
			found = true
		}
	}
	if !found {
		t.Fatalf("claude-agent-acp exposed no model config option: %+v", ns.ConfigOptions)
	}
	if id, value, ok := modelOption([]configOption{{ID: "model", CurrentValue: "default"}}, "claude-sonnet-5-5"); !ok || id != "model" || value != "claude-sonnet-5-5" {
		t.Fatalf("model option mapping = %q %q %v, want the requested id passed through", id, value, ok)
	}
	for _, asked := range []string{"claude-sonnet-5-5", "shady2k-gateway/claude-sonnet-5-5", "sonnet"} {
		res, err := client.Call(ctx, "session/set_config_option", map[string]any{
			"sessionId": ns.SessionID, "configId": "model", "value": asked,
		})
		if err != nil {
			t.Fatalf("session/set_config_option %s: %v", asked, err)
		}
		if got := configValueOf(res, "model"); got != "sonnet" {
			t.Fatalf("model asked for %q resolved to %q, want the adapter's sonnet entry", asked, got)
		}
	}
	if err := client.CloseSession(ctx, ns.SessionID); err != nil {
		t.Fatalf("session/close: %v", err)
	}
}

// TestUnitFile checks the two units boxd ships: the bundle layout, which runs
// the daemon out of /opt/box, and the installed layout, which is the image's own
// /usr/local/bin/boxd.
func TestUnitFile(t *testing.T) {
	bundle := []string{
		"ExecStart=/opt/box/bin/boxd",
		"--socket /run/boxd/boxd.sock",
		"--state-dir /var/lib/boxd",
		"--runtime-dir /run/boxd",
		"--secrets-dir /run/box/secrets",
		"--local-dir /etc/box/local",
		"ExecStartPre=/bin/sh -c 'for i in $$(seq 1 300); do mountpoint -q /opt/box && mountpoint -q /run/box/secrets && mountpoint -q /etc/box/local",
		"TimeoutStartSec=330",
		"Environment=PATH=/opt/box/bin:",
		"Restart=always",
		"StateDirectory=boxd",
		"RuntimeDirectory=boxd",
		"OOMPolicy=continue",
		"OOMScoreAdjust=-800",
		"WantedBy=multi-user.target",
	}
	for _, want := range bundle {
		if !strings.Contains(UnitFile, want) {
			t.Errorf("the bundle unit is missing %q", want)
		}
	}
	if strings.Contains(UnitFile, "/usr/local/bin/boxd") {
		t.Errorf("the bundle unit must not start /usr/local/bin/boxd:\n%s", UnitFile)
	}

	installed := []string{
		"ExecStart=/usr/local/bin/boxd",
		"--state-dir /var/lib/boxd",
		"ExecStartPre=/bin/sh -c 'for i in $$(seq 1 300); do mountpoint -q /run/box/secrets && mountpoint -q /etc/box/local",
		"TimeoutStartSec=330",
		"Environment=PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin",
		"Restart=always",
		"StateDirectory=boxd",
		"RuntimeDirectory=boxd",
		"OOMPolicy=continue",
		"OOMScoreAdjust=-800",
		"WantedBy=multi-user.target",
	}
	for _, want := range installed {
		if !strings.Contains(InstalledUnitFile, want) {
			t.Errorf("the installed unit is missing %q", want)
		}
	}
	if strings.Contains(InstalledUnitFile, "/opt/box") {
		t.Errorf("the installed unit belongs to an image without a bundle, so it must not name /opt/box:\n%s", InstalledUnitFile)
	}
	// The mounts of a box arrive after the boot: Lima writes the fstab lines of an
	// instance and mounts the shares once the guest answers, a baked image
	// carries no line for them at all, and a box whose bundle moved carries the
	// lines of the instance before it. A unit that required those mount units was
	// refused at local-fs time and never ran at all (measured after `box
	// upgrade`: the box came up with no daemon).
	for _, unit := range []string{UnitFile, InstalledUnitFile} {
		if strings.Contains(unit, "RequiresMountsFor=") || strings.Contains(unit, "WantsMountsFor=") {
			t.Errorf("a unit must wait for its mounts instead of requiring them, because they arrive after the boot:\n%s", unit)
		}
	}
}
