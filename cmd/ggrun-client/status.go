package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

type serverProgress struct {
	InFlight    *int      `json:"messages_in_flight"`
	LastRequest time.Time `json:"last_request_at"`
	Progress    *struct {
		Line string `json:"line"`
	} `json:"progress"`
}

type routerStatus struct {
	Active, Queued, Limit int
	// ExpectedWaitMS is the server's estimate for the last queued request;
	// servers before ggrun#144 omit it and it stays 0 (unknown).
	ExpectedWaitMS int64 `json:"expected_wait_ms"`
}

// Waiting this long for response headers while the server reports no request
// at all means the request is lost between the two machines.
const lostAfter = 20 * time.Second

func status(args []string) error {
	return statusTo(args, os.Stdin, os.Stdout)
}

// takeFlag removes "--flag value" from args.
func takeFlag(args []string, flag string) (string, []string) {
	for i := 0; i+1 < len(args); i++ {
		if args[i] == flag {
			return args[i+1], append(append([]string{}, args[:i]...), args[i+2:]...)
		}
	}
	return "", args
}

// statusTo prints ggrun's status line. With --wrap-command the user's own
// status-line command also runs on the same stdin (Claude's session JSON); its
// output comes first, then ggrun's line: joined by " | " when the user's output
// is a single line, otherwise ggrun's line goes on its own last line.
func statusTo(args []string, in io.Reader, out io.Writer) error {
	statePath, rest := takeFlag(args, "--relay-state")
	wrap, rest := takeFlag(rest, "--wrap-command")
	if b64, r := takeFlag(rest, "--wrap-command-b64"); b64 != "" {
		rest = r
		if b, err := base64.RawURLEncoding.DecodeString(b64); err == nil {
			wrap = string(b)
		}
	}
	var user chan string
	if wrap != "" {
		stdin, _ := io.ReadAll(io.LimitReader(in, 4<<20))
		user = make(chan string, 1)
		go func() { user <- runUserStatus(wrap, stdin, userStatusTimeout) }()
	}
	line := ggrunStatus(rest, statePath)
	if user != nil {
		if u := <-user; u != "" {
			if strings.Contains(u, "\n") {
				line = u + "\n" + line
			} else {
				line = u + " | " + line
			}
		}
	}
	fmt.Fprintln(out, line)
	return nil
}

const userStatusTimeout = 1500 * time.Millisecond

// runUserStatus runs the user's command through the platform shell with the
// session JSON on stdin. Any failure or timeout yields "".
func runUserStatus(command string, stdin []byte, timeout time.Duration) string {
	// The command runs in its own process group, so a signal that stops this
	// process must also stop the command.
	sctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
	defer stop()
	ctx, cancel := context.WithTimeout(sctx, timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, statusShell(command)[0], statusShell(command)[1:]...)
	var buf bytes.Buffer
	cmd.Stdin = bytes.NewReader(stdin)
	cmd.Stdout = &buf
	setProcessGroup(cmd)
	cmd.WaitDelay = 200 * time.Millisecond
	if cmd.Run() != nil {
		return ""
	}
	return strings.TrimRight(buf.String(), "\r\n")
}

func ggrunStatus(rest []string, statePath string) string {
	name, err := nameFlag("status", rest)
	if err != nil {
		return "ggrun: status unavailable"
	}
	c, err := load(name)
	if err != nil {
		return "ggrun: reconnect needed"
	}
	ctx, cancel := context.WithTimeout(context.Background(), 1500*time.Millisecond)
	defer cancel()
	var sp *serverProgress
	var rt *routerStatus
	var p serverProgress
	code, reqErr := statusGet(ctx, c, "/ggrun/progress", &p)
	if reqErr == nil && code == 200 {
		sp = &p
	} else if reqErr == nil && code == 404 {
		var r routerStatus
		if code, reqErr = statusGet(ctx, c, "/ggrun/router", &r); reqErr == nil && code == 200 {
			rt = &r
		}
	}
	if reqErr == nil && code != 200 {
		reqErr = fmt.Errorf("HTTP %d", code)
	}
	var rs *relayState
	if statePath != "" {
		if s, err := readRelayState(statePath); err == nil {
			rs = &s
		}
	}
	current := ""
	if path, err := exec.LookPath("claude"); err == nil {
		if resolved, err := filepath.EvalSymlinks(path); err == nil {
			current = resolved
		}
	}
	return statusLine(sp, rt, reqErr, rs, time.Now(), current)
}

func statusGet(ctx context.Context, c connection, path string, out any) (int, error) {
	req, err := http.NewRequestWithContext(ctx, "GET", c.URL+path, nil)
	if err != nil {
		return 0, err
	}
	req.Header.Set("Authorization", "Bearer "+c.Token)
	cl := &http.Client{Transport: remoteTransport(), CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := cl.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == 200 {
		if err = json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(out); err != nil {
			return 0, err
		}
	}
	return resp.StatusCode, nil
}

func short(d time.Duration) string {
	switch {
	case d < time.Minute:
		return fmt.Sprintf("%ds", int(d.Seconds()))
	case d < time.Hour:
		return fmt.Sprintf("%dm%02ds", int(d.Minutes()), int(d.Seconds())%60)
	default:
		return fmt.Sprintf("%dh%02dm", int(d.Hours()), int(d.Minutes())%60)
	}
}

func statusLine(sp *serverProgress, rt *routerStatus, reqErr error, rs *relayState, now time.Time, claudePath string) string {
	var parts []string
	switch {
	case reqErr != nil:
		parts = append(parts, "ggrun · server unreachable")
	case sp != nil && sp.Progress != nil && sp.Progress.Line != "":
		line := sp.Progress.Line
		line = strings.Replace(line, "ggrun · local ", "ggrun · server ", 1)
		parts = append(parts, line)
	case rt != nil:
		line := fmt.Sprintf("ggrun · active %d/%d · queued %d", rt.Active, rt.Limit, rt.Queued)
		if rt.Queued > 0 && rt.ExpectedWaitMS > 0 {
			line += " (~" + short(time.Duration(rt.ExpectedWaitMS)*time.Millisecond) + " wait)"
		}
		parts = append(parts, line)
	default:
		parts = append(parts, "ggrun · connected")
	}
	if rs == nil {
		return strings.Join(parts, " · ")
	}
	if len(rs.InFlight) > 0 {
		q := rs.InFlight[0]
		age := now.Sub(q.Started)
		switch {
		case q.Phase == "generation" && !q.LastProgress.IsZero() && now.Sub(q.LastProgress) > time.Minute:
			parts = append(parts, "⚠ no model progress for "+short(now.Sub(q.LastProgress)))
		case !q.Headers.IsZero() && !q.LastByte.IsZero() && now.Sub(q.LastByte) > time.Minute:
			parts = append(parts, "⚠ no data for "+short(now.Sub(q.LastByte)))
		case !q.Headers.IsZero():
			if q.Phase == "unknown" {
				parts = append(parts, "model progress unknown · "+short(age))
			}
		case reqErr == nil && sp != nil && sp.InFlight != nil && *sp.InFlight == 0 && age > lostAfter:
			parts = append(parts, "⚠ request not reaching server · "+short(age))
		case reqErr != nil:
			parts = append(parts, "waiting "+short(age))
		case q.Phase == "unknown":
			parts = append(parts, "model progress unknown · "+short(age))
		}
	}
	if rs.ConsecutiveErr > 0 && now.Sub(rs.LastErrorAt) < 2*time.Minute {
		parts = append(parts, fmt.Sprintf("⚠ request failed · check Claude retry/pause state (%d)", rs.ConsecutiveErr))
	}
	if !rs.Qualified && rs.ClaudeVersion != "" {
		parts = append(parts, "untested Claude "+rs.ClaudeVersion)
	}
	if claudePath != "" && rs.ClaudePath != "" && claudePath != rs.ClaudePath {
		parts = append(parts, "Claude changed on disk · restart to use it")
	}
	return strings.Join(parts, " · ")
}
