package main

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/raketenkater/ggrun/clientkit"
)

// Claude Code versions. targetClaudeVersion is the oldest release the
// connector supports; controlsClaudeVersion is the oldest with the hook and
// plugin behavior main-model review need. Newer releases run with
// a warning: if one changes hook semantics, review fails closed (blocks the
// tool) rather than approving anything.
const (
	targetClaudeVersion   = "2.1.307"
	controlsClaudeVersion = "2.1.316"
)

// qualifiedClaude reports a release this client was live-tested on
// (2.1.319: main-model review, 2026-11-06).
func qualifiedClaude(v string) bool {
	return v == targetClaudeVersion || v == controlsClaudeVersion || v == "2.1.319"
}

// claudeAtLeast compares dotted numeric versions; unparsable is false.
func claudeAtLeast(v, min string) bool {
	parse := func(s string) ([3]int, bool) {
		var out [3]int
		parts := strings.Split(s, ".")
		if len(parts) != 3 {
			return out, false
		}
		for i, p := range parts {
			n, err := strconv.Atoi(p)
			if err != nil || n < 0 {
				return out, false
			}
			out[i] = n
		}
		return out, true
	}
	a, ok1 := parse(v)
	b, ok2 := parse(min)
	if !ok1 || !ok2 {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return a[i] > b[i]
		}
	}
	return true
}

var cloudProviders = []string{"CLAUDE_CODE_USE_BEDROCK", "CLAUDE_CODE_USE_VERTEX", "CLAUDE_CODE_USE_FOUNDRY", "CLAUDE_CODE_USE_ANTHROPIC_AWS", "CLAUDE_CODE_USE_MANTLE"}

type childExit struct{ code int }

func (e *childExit) Error() string {
	return fmt.Sprintf("Claude Code exited with status %d; the server remains running", e.code)
}

func claudeExecutable(allowUntested bool) (string, string, error) {
	path, err := exec.LookPath("claude")
	if err != nil {
		return "", "", fmt.Errorf("Claude Code is missing on this computer; install it from https://code.claude.com/docs/en/setup, then rerun doctor")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	b, err := exec.CommandContext(ctx, path, "--version").Output()
	if err != nil {
		return "", "", fmt.Errorf("cannot read Claude Code version")
	}
	v := regexp.MustCompile(`\b[0-9]+\.[0-9]+\.[0-9]+\b`).FindString(string(b))
	if !claudeAtLeast(v, targetClaudeVersion) && !allowUntested {
		return "", v, fmt.Errorf("Claude Code %s is older than this client supports (%s or newer; %s or newer for main-model review); update with claude install %s", v, targetClaudeVersion, controlsClaudeVersion, controlsClaudeVersion)
	}
	return path, v, nil
}

func transportConflict() error {
	for _, k := range cloudProviders {
		if v := strings.ToLower(os.Getenv(k)); v != "" && v != "0" && v != "false" {
			return fmt.Errorf("%s selects a cloud transport; unset it in this terminal to use your saved ggrun connection", k)
		}
	}
	for _, line := range strings.Split(os.Getenv("ANTHROPIC_CUSTOM_HEADERS"), "\n") {
		key, _, _ := strings.Cut(line, ":")
		if strings.EqualFold(strings.TrimSpace(key), "Authorization") || strings.EqualFold(strings.TrimSpace(key), "X-Api-Key") {
			return fmt.Errorf("ANTHROPIC_CUSTOM_HEADERS contains an authentication override; remove it in this terminal to use the saved gateway credential")
		}
	}
	return nil
}

type launchOptions struct {
	name, resume            string
	resuming, allowUntested bool
	installClaude           bool
	args                    []string
	localControls           bool
	controlTimeout          time.Duration
	goalFile                string
	goalOnly, noToolReview  bool
	effort                  string
}

// effortLevels are the Claude Code effort levels a user may choose. The server
// maps a level the model's chat template does not accept onto the nearest one
// it does, so any of these is safe on every model.
var effortLevels = []string{"low", "medium", "high", "xhigh", "max"}

// withEffort sets the user's effort over the server default and any inherited
// CLAUDE_CODE_EFFORT_LEVEL. An empty effort leaves env unchanged.
func withEffort(env []string, effort string) []string {
	if effort == "" {
		return env
	}
	out := make([]string, 0, len(env)+1)
	for _, kv := range env {
		// Windows variable names are case-insensitive.
		if key, _, _ := strings.Cut(kv, "="); !strings.EqualFold(key, "CLAUDE_CODE_EFFORT_LEVEL") {
			out = append(out, kv)
		}
	}
	return append(out, "CLAUDE_CODE_EFFORT_LEVEL="+effort)
}

func launchOptionsFor(args []string) (launchOptions, error) {
	o := launchOptions{name: "default", controlTimeout: 10 * time.Minute}
	for i := 0; i < len(args); i++ {
		switch a := args[i]; a {
		case "--":
			o.args = append([]string{}, args[i+1:]...)
			return o, nil
		case "--connection":
			i++
			if i == len(args) {
				return o, fmt.Errorf("--connection requires a name")
			}
			o.name = args[i]
		case "--effort":
			i++
			if i == len(args) || !slices.Contains(effortLevels, args[i]) {
				return o, fmt.Errorf("--effort requires one of %s", strings.Join(effortLevels, ", "))
			}
			o.effort = args[i]
		case "--install-claude":
			o.installClaude = true
		case "--allow-untested-claude":
			o.allowUntested = true
		case "--local-controls", "--tool-review":
			o.localControls = true
		case "--goal-only":
			o.goalOnly = true
		case "--no-tool-review":
			o.noToolReview = true
		case "--goal-file":
			i++
			if i == len(args) {
				return o, fmt.Errorf("--goal-file requires a path on this client computer")
			}
			o.goalFile = args[i]
		case "--control-timeout":
			i++
			if i == len(args) {
				return o, fmt.Errorf("--control-timeout requires a duration")
			}
			var err error
			o.controlTimeout, err = time.ParseDuration(args[i])
			if err != nil {
				return o, err
			}
		case "--resume":
			o.resuming = true
			if i+1 < len(args) && !strings.HasPrefix(args[i+1], "-") {
				i++
				o.resume = args[i]
			}
		default:
			return o, fmt.Errorf("unknown client option %q; pass Claude arguments after --", a)
		}
	}
	return o, nil
}

type session struct {
	ID, ModelID string
	RunID       string `json:"run_id,omitempty"`
	Context     int
	Version     int
	Controls    bool `json:"controls,omitempty"`
	Goals       bool `json:"goals,omitempty"`
	// Dir lets the client TUI list and resume recent projects from anywhere.
	Dir string `json:"dir,omitempty"`
}

func sessionPath(name string) (string, error) {
	cwd, err := os.Getwd()
	if err != nil {
		return "", err
	}
	return sessionPathForDir(name, cwd)
}

func sessionPathForDir(name, cwd string) (string, error) {
	if !namePattern.MatchString(name) {
		return "", fmt.Errorf("invalid connection name")
	}
	if !filepath.IsAbs(cwd) {
		return "", fmt.Errorf("session project directory must be absolute")
	}
	cwd = filepath.Clean(cwd)
	if resolved, err := filepath.EvalSymlinks(cwd); err == nil {
		cwd = resolved
	}
	sum := sha256.Sum256([]byte(cwd))
	root, err := configRoot()
	if err != nil {
		return "", err
	}
	return filepath.Join(root, "sessions", name+"-"+hex.EncodeToString(sum[:16])+".json"), nil
}
func newSession(p clientkit.Profile) (session, error) {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return session{}, err
	}
	b[6] = (b[6] & 15) | 64
	b[8] = (b[8] & 63) | 128
	h := hex.EncodeToString(b)
	return session{ID: h[:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:], ModelID: p.ModelID, Context: p.ContextPerSlot, Version: 1}, nil
}
func resumedSession(path, id string, p clientkit.Profile) (session, error) {
	var s session
	b, err := clientkit.ReadPrivate(path)
	if err != nil {
		return s, fmt.Errorf("no verified session for this connection and project; start a new session first")
	}
	if json.Unmarshal(b, &s) != nil || s.Version != 1 || s.ID == "" {
		return s, fmt.Errorf("saved session metadata is invalid")
	}
	if id != "" && id != s.ID {
		return s, fmt.Errorf("this client only resumes the last verified session in this project (%s)", s.ID)
	}
	if s.ModelID != p.ModelID {
		return s, fmt.Errorf("server model/backend identity changed; start a new session to avoid silently routing the existing conversation to another model")
	}
	if p.ContextPerSlot < s.Context {
		return s, fmt.Errorf("served context decreased from %d to %d tokens; restore the previous capacity or start a new session", s.Context, p.ContextPerSlot)
	}
	s.Context = p.ContextPerSlot
	return s, nil
}
func saveSession(path string, s session) error {
	b, err := json.Marshal(s)
	if err != nil {
		return err
	}
	// An existing session file is private and owned by this connector. Replacing
	// only this exact path never touches Claude's own transcripts or settings.
	return clientkit.ReplacePrivate(path, b)
}

func launch(args []string) error {
	o, err := launchOptionsFor(args)
	if err != nil {
		return err
	}
	if o.goalOnly && o.goalFile == "" {
		return fmt.Errorf("--goal-only requires --goal-file FILE; use native /goal inside Claude for native goals")
	}
	if o.goalOnly || o.noToolReview {
		o.localControls = false
	}
	if err = transportConflict(); err != nil {
		return err
	}
	c, err := load(o.name)
	if err != nil {
		return err
	}
	o.args, err = customizedArgs(o.name, o.args)
	if err != nil {
		return err
	}
	p, err := inspect(c)
	if err != nil {
		return err
	}
	for _, role := range []struct {
		enabled, goal bool
		label         string
	}{{o.goalFile != "", true, "Client goal evaluator"}, {o.localControls, false, "Extra tool reviewer"}} {
		if !role.enabled {
			continue
		}
		target, e := selectedControlTarget(o.name, p, role.goal)
		if e != nil {
			return e
		}
		fmt.Fprintf(os.Stderr, "[ggrun-client] %s: %s, %d tokens; server may fall back to main: %t\n", role.label, target.alias, target.context, target.fallback)
	}
	if err = settingsConflict(c, p, o.args); err != nil {
		return err
	}
	if err = ensureClaudeForLaunch(o.installClaude || installClaudeOptIn()); err != nil {
		return err
	}
	path, v, err := claudeExecutable(o.allowUntested)
	if err != nil {
		return err
	}
	if (o.localControls || o.goalFile != "") && !claudeAtLeast(v, controlsClaudeVersion) && !o.allowUntested {
		return fmt.Errorf("main-model review need Claude Code %s or newer; update with claude install %s", controlsClaudeVersion, controlsClaudeVersion)
	}
	if !qualifiedClaude(v) {
		fmt.Fprintf(os.Stderr, "[ggrun-client] Claude Code %s is newer than the tested %s; it should work, and the status line marks it untested.\n", v, controlsClaudeVersion)
	}
	sessionFile, err := sessionPath(o.name)
	if err != nil {
		return err
	}
	lease, err := acquireSessionLease(sessionFile)
	if err != nil {
		return err
	}
	defer lease.Close()
	var s session
	if o.resuming {
		s, err = resumedSession(sessionFile, o.resume, p)
	} else {
		s, err = newSession(p)
	}
	if err != nil {
		return err
	}
	run, err := newSession(p)
	if err != nil {
		return err
	}
	s.RunID = run.ID
	// Prevent CLI overrides from invalidating model/context/session assumptions.
	for _, a := range o.args {
		k, _, _ := strings.Cut(a, "=")
		// Compact short options can hide resume/continue, such as -rID or
		// -vrc. Require their separate forms so the connector owns the session.
		if len(k) > 2 && strings.HasPrefix(k, "-") && !strings.HasPrefix(k, "--") && strings.ContainsAny(k[1:], "rc") {
			return fmt.Errorf("compact short option %q can override the verified session; use separate flags and the client's --resume option", k)
		}
		switch k {
		case "--model", "--fallback-model", "--session-id", "--resume", "-r", "--continue", "-c", "--fork-session":
			return fmt.Errorf("%s conflicts with the verified connection/session; use the client's --resume option", k)
		}
	}
	statePath, err := relayStatePath(o.name)
	if err != nil {
		return err
	}
	childArgs, err := clientArgs(o.args, o.name, p, statePath)
	if err != nil {
		return err
	}
	if o.localControls {
		childArgs, err = controlArgs(childArgs, o.name, o.controlTimeout)
		if err != nil {
			return err
		}
		fmt.Fprintln(os.Stderr, "[ggrun-client] Optional extra ggrun tool review enabled.")
	}
	if o.goalFile != "" {
		childArgs, err = configuredControlArgs(childArgs, o.name, o.controlTimeout, []string{"Stop", "StopFailure", "UserPromptSubmit"}, s.RunID)
		if err != nil {
			return err
		}
		pluginDir, err := os.MkdirTemp(filepath.Dir(sessionFile), "goal-command-")
		if err != nil {
			return err
		}
		defer os.RemoveAll(pluginDir)
		if err = writeControlPlugin(pluginDir); err != nil {
			return err
		}
		childArgs = append([]string{"--plugin-dir", pluginDir}, childArgs...)
		fmt.Fprintln(os.Stderr, "[ggrun-client] Client goal controller enabled; do not also activate native /goal. Extra ggrun tool review:", o.localControls)
	}
	if o.resuming {
		childArgs = append([]string{"--resume", s.ID}, childArgs...)
		fmt.Fprintln(os.Stderr, "Resuming laptop session. The server may need to prefill again after a restart.")
	} else {
		childArgs = append([]string{"--session-id", s.ID}, childArgs...)
	}
	s.Controls = o.localControls
	s.Goals = o.goalFile != ""
	if cwd, err := os.Getwd(); err == nil {
		if resolved, err := filepath.EvalSymlinks(cwd); err == nil {
			cwd = resolved
		}
		s.Dir = cwd
	}
	fmt.Fprintf(os.Stderr, "[ggrun-client] %s · %d tokens/slot · Claude %s · tools/files in current directory\n", p.ModelName, p.ContextPerSlot, v)
	resolved, _ := filepath.EvalSymlinks(path)
	rl, err := startRelay(c.URL, statePath, relayState{ClaudeVersion: v, ClaudePath: resolved, Qualified: qualifiedClaude(v)})
	if err != nil {
		return err
	}
	defer rl.Close()
	cmd := exec.Command(path, childArgs...)
	if s.Goals {
		// Bind the condition to the actual selected new/resumed session before
		// Claude can emit its first Stop event. Never reuse a stale goal binding.
		if err = setGoalForSession(o.name, s, o.goalFile); err != nil {
			return err
		}
		defer func() {
			if e := pauseGoal(sessionFile+".goal", s.ID, s.RunID, "Client session ended; relaunch with the goal file to continue."); e != nil {
				fmt.Fprintln(os.Stderr, "[ggrun-client] could not persist goal pause:", e)
			}
		}()
	}
	// Claude talks to the loopback relay, which detects a dead server path in
	// about a minute and fails the request so Claude retries on a new
	// connection. Unknown queue/prefill silence stays unbounded by default;
	// identified generation has a separate semantic-progress idle budget.
	cmd.Env, err = claudeEnvironment(p, rl.URL(), c.Token, o.args)
	if err != nil {
		return err
	}
	cmd.Env = withEffort(cmd.Env, o.effort)
	// ggrun routes separate Claude Code classifier requests. Local model
	// responses do not carry the Anthropic server-side safeguard verdict.
	if _, configured := os.LookupEnv("CLAUDE_CODE_AUTO_MODE_SERVER"); !configured {
		cmd.Env = append(cmd.Env, "CLAUDE_CODE_AUTO_MODE_SERVER=0")
	}
	// Versions are qualified per release; an in-session auto-update would run
	// an untested Claude on the next launch.
	cmd.Env = append(cmd.Env, "DISABLE_AUTOUPDATER=1")
	cmd.Stdin = os.Stdin
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	release := holdInterrupt()
	defer release()
	if err = saveSession(sessionFile, s); err != nil {
		return fmt.Errorf("save verified session before launch: %w", err)
	}
	if err = cmd.Start(); err != nil {
		return fmt.Errorf("start Claude Code: %w", err)
	}
	err = cmd.Wait()
	if err != nil {
		if exit, ok := err.(*exec.ExitError); ok {
			return &childExit{exit.ExitCode()}
		}
		return err
	}
	return nil
}

func hasFlag(args []string, name string) bool {
	for _, a := range args {
		if a == name || strings.HasPrefix(a, name+"=") {
			return true
		}
	}
	return false
}
func clientArgs(extra []string, name string, p clientkit.Profile, relayState string) ([]string, error) {
	args := append([]string{}, extra...)
	if p.Policy.WorkflowHook {
		args = clientkit.WorkflowPromptArgs(args)
	}
	if !hasFlag(extra, "--permission-mode") {
		mode := os.Getenv("GGRUN_CLAUDE_PERMISSION_MODE")
		if mode == "" {
			mode = "auto"
			if !p.SeparateWorker {
				fmt.Fprintln(os.Stderr, "[ggrun-client] Auto mode: reviews use the main model; long review prompts can exceed Claude's classifier deadline without a fast reviewer.")
			}
		}
		if mode != "inherit" {
			args = append([]string{"--permission-mode", mode}, args...)
		}
	}
	// Existing custom settings remain authoritative. Supply only our narrow
	// hook/status additions and never write the user's Claude settings files.
	if !hasFlag(extra, "--settings") {
		exe, err := os.Executable()
		if err != nil {
			return nil, err
		}
		hook := map[string]any{"type": "command", "command": shellCommand(exe, "workflow-hook"), "timeout": 5}
		if runtime.GOOS == "windows" {
			hook["shell"] = "powershell"
		}
		settings := map[string]any{}
		if _, configured := os.LookupEnv("CLAUDE_CODE_AUTO_MODE_SERVER"); !configured {
			// A user settings.json env block is applied after the inherited
			// environment and would bring back Claude's "auto mode is not
			// eligible with this gateway" notice; --settings outranks it.
			settings["env"] = map[string]string{"CLAUDE_CODE_AUTO_MODE_SERVER": "0"}
		}
		if p.Policy.WorkflowHook {
			settings["hooks"] = map[string]any{"PreToolUse": []any{map[string]any{"matcher": "Workflow", "hooks": []any{hook}}}}
		}
		if sl, yield := composedStatusLine(exe, name, relayState); !yield && os.Getenv("GGRUN_CLAUDE_PROGRESS") != "0" {
			settings["statusLine"] = sl
		}
		b, err := json.Marshal(settings)
		if err != nil {
			return nil, err
		}
		args = append([]string{"--settings", string(b)}, args...)
	} else {
		fmt.Fprintln(os.Stderr, "[ggrun-client] custom --settings supplied; keep the Workflow timeout hook configured for long local-model workflows")
	}
	if !hasFlag(extra, "--disallowedTools") {
		args = append([]string{"--disallowedTools", "WebSearch"}, args...)
	}
	if !hasFlag(extra, "--mcp-config") {
		if _, err := exec.LookPath("uvx"); err == nil {
			args = append([]string{"--mcp-config", `{"mcpServers":{"ddg-search":{"command":"uvx","args":["duckduckgo-mcp-server"]}}}`}, args...)
			if !hasFlag(extra, "--allowedTools") && !hasFlag(extra, "--allowed-tools") {
				args = append([]string{"--allowedTools", "mcp__ddg-search__search,mcp__ddg-search__fetch_content"}, args...)
			}
		} else {
			fmt.Fprintln(os.Stderr, "[ggrun-client] add a search MCP or install uvx on this laptop for web research")
		}
	}
	return args, nil
}
func shellCommand(parts ...string) string {
	out := make([]string, len(parts))
	for i, s := range parts {
		if runtime.GOOS == "windows" {
			out[i] = "'" + strings.ReplaceAll(s, "'", "''") + "'"
		} else {
			out[i] = "'" + strings.ReplaceAll(s, "'", "'\\''") + "'"
		}
	}
	prefix := ""
	if runtime.GOOS == "windows" {
		prefix = "& "
	}
	return prefix + strings.Join(out, " ")
}

// composedStatusLine builds the statusLine for --settings. A user statusLine of
// type "command" is wrapped so both lines show; any other custom type yields
// (yield=true) and is left alone.
func composedStatusLine(exe, name, relayState string) (sl map[string]any, yield bool) {
	user, custom := userStatusLine()
	u := map[string]any{}
	if custom {
		if json.Unmarshal(user, &u) != nil || u["type"] != "command" {
			return nil, true
		}
		if c, _ := u["command"].(string); strings.TrimSpace(c) == "" {
			return nil, true
		}
	}
	userCommand, _ := u["command"].(string)
	// Status-line commands use the platform's normal shell.
	parts := []string{exe, "status", "--name", name}
	if relayState != "" {
		parts = append(parts, "--relay-state", relayState)
	}
	var cmd string
	if runtime.GOOS == "windows" {
		cmd = `"` + exe + `" status --name ` + name
		if relayState != "" {
			cmd += ` --relay-state "` + relayState + `"`
		}
		if custom {
			// base64 avoids shell-specific quoting of an arbitrary command.
			cmd += " --wrap-command-b64 " + base64.RawURLEncoding.EncodeToString([]byte(userCommand))
		}
	} else {
		if custom {
			parts = append(parts, "--wrap-command", userCommand)
		}
		cmd = shellCommand(parts...)
	}
	// Keep the user's other keys (padding, refreshInterval, ...); only the
	// command is replaced.
	u["type"], u["command"] = "command", cmd
	if _, ok := u["padding"]; !ok {
		u["padding"] = 0
	}
	if _, ok := u["refreshInterval"]; !ok {
		u["refreshInterval"] = 2
	}
	return u, false
}

// userStatusLine returns the effective user statusLine. Later files win, the
// same order Claude Code applies: user, then project, then project-local.
func userStatusLine() (json.RawMessage, bool) {
	// CLAUDE_CONFIG_DIR replaces ~/.claude in Claude Code.
	var files []string
	if d := os.Getenv("CLAUDE_CONFIG_DIR"); d != "" {
		files = append(files, filepath.Join(d, "settings.json"))
	} else if home, err := os.UserHomeDir(); err == nil {
		files = append(files, filepath.Join(home, ".claude", "settings.json"))
	}
	files = append(files, filepath.Join(".claude", "settings.json"), filepath.Join(".claude", "settings.local.json"))
	var found json.RawMessage
	for _, path := range files {
		b, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		var m map[string]json.RawMessage
		if json.Unmarshal(b, &m) == nil {
			if v, ok := m["statusLine"]; ok && string(v) != "null" {
				found = v
			}
		}
	}
	return found, found != nil
}
func workflowHook(in io.Reader, out io.Writer) error {
	var input struct {
		ToolName   string                 `json:"tool_name"`
		ToolInput  map[string]interface{} `json:"tool_input"`
		Transcript string                 `json:"transcript_path"`
	}
	if err := json.NewDecoder(io.LimitReader(in, 4<<20)).Decode(&input); err != nil {
		return fmt.Errorf("invalid Workflow hook input")
	}
	if input.ToolName != "Workflow" || input.ToolInput == nil {
		_, err := io.WriteString(out, "{}\n")
		return err
	}
	result := map[string]any{"hookEventName": "PreToolUse"}
	if err := clientkit.PatchWorkflowInput(input.ToolInput, input.Transcript); err != nil {
		result["permissionDecision"] = "deny"
		result["permissionDecisionReason"] = fmt.Sprintf("Cannot apply the local-model timeout policy: %v; retry with script or scriptPath", err)
	} else {
		// Updating the script never grants permission; normal user/reviewer policy
		// must still decide whether the Workflow tool may execute.
		result["updatedInput"] = input.ToolInput
	}
	return json.NewEncoder(out).Encode(map[string]any{"hookSpecificOutput": result})
}

// claudeEnvironment is the environment Claude Code starts with, before the
// launch-only additions. doctor uses it too so its estimate matches a launch.
func claudeEnvironment(p clientkit.Profile, url, token string, args []string) ([]string, error) {
	return applyWorkflowSettingsCapacity(withLoopbackNoProxy(p.Environment(url, token, os.Environ())), p, args)
}
