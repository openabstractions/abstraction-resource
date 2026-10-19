//go:build !windows

package platform

import (
	"bytes"
	"fmt"
	"os/exec"
	"runtime"
	"strings"
)

// The inhibitor is a child that lives exactly as long as its stdin: our end of
// the pipe closes when this process exits, however it exits, and cat goes with
// it. That is the lifetime a D-Bus inhibitor fd has, without a D-Bus client.
// The echo arrives once the inhibitor is in place, so the hold is real on return.
// KeepAwake keeps the system out of sleep and lets the display follow the
// person's settings: macOS caffeinate -i, Linux systemd-inhibit idle:sleep.
func KeepAwake(who, why string) (func(), error) { return keepAwake(who, why, false) }

// KeepDisplayAwake also keeps the display on (macOS caffeinate -di). Only a
// person's own tool asks for it; no wake lease does.
// Only oa-journeys uses it; product GPU work holds the system request alone.
func KeepDisplayAwake(who, why string) (func(), error) { return keepAwake(who, why, true) }

func keepAwake(who, why string, display bool) (func(), error) {
	var c *exec.Cmd
	if runtime.GOOS == "darwin" {
		flags := "-i"
		if display {
			flags = "-di"
		}
		c = exec.Command("caffeinate", flags, "sh", "-c", "echo; exec cat")
	} else {
		c = exec.Command("systemd-inhibit", "--what=idle:sleep", "--mode=block",
			"--who="+who, "--why="+why, "sh", "-c", "echo; exec cat")
	}
	in, err := c.StdinPipe()
	if err != nil {
		return nil, err
	}
	out, err := c.StdoutPipe()
	if err != nil {
		return nil, err
	}
	// The refusal a caller has to act on is the inhibitor's own words. Without
	// them a machine that has no seat to inhibit, one whose policy says no, and
	// one where the tool is simply absent all arrive as a bare EOF on the pipe.
	var refusal bytes.Buffer
	c.Stderr = &refusal
	if err := c.Start(); err != nil {
		return nil, err
	}
	if _, err := out.Read(make([]byte, 1)); err != nil {
		in.Close()
		waited := c.Wait()
		if said := strings.TrimSpace(refusal.String()); said != "" {
			return nil, fmt.Errorf("%s: %s", c.Args[0], said)
		}
		if waited != nil {
			return nil, fmt.Errorf("%s: %w", c.Args[0], waited)
		}
		return nil, fmt.Errorf("%s: %w", c.Args[0], err)
	}
	return func() {
		in.Close()
		c.Wait()
	}, nil
}
