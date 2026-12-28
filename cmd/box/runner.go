package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"slices"
	"strings"
	"time"
)

// Cmd is one external command (incus or git).
type Cmd struct {
	Name   string
	Args   []string
	Env    []string  // added to the inherited environment
	Unset  []string  // names taken out of the inherited environment
	Dir    string    // working directory; "" is the current one
	Stdin  io.Reader // optional input for the command
	Stdout io.Writer // when set, stdout streams here instead of into Result.Stdout
	Stderr io.Writer // when set, stderr streams here instead of into Result.Stderr
	// Console lets the command talk to the person at this terminal (an installer, sudo).
	Console bool
	// Progress, when set, hears how far a recursive file pull is: the bytes copied, their total (0
	// when unknown), and why a connection dropped when one did and is tried again. Only
	// incusRunner calls it, from one goroutine at a time.
	Progress func(got, total int64, dropped error)
}

// Result is what a finished command left behind.
type Result struct {
	Stdout, Stderr string
	Code           int
}

// Runner runs external commands. A nonzero exit is a Result, not an error;
// the error is for commands that could not start or were cancelled.
type Runner interface {
	Run(ctx context.Context, c Cmd) (Result, error)
}

type execRunner struct{}

// cancelledPipeWait is how long a cancelled command's output may stay open after the kill. A
// process it started can hold it far longer: Git Bash's half-made child waits 300 s for a parent
// killed while forking (#755).
const cancelledPipeWait = 2 * time.Second

func (execRunner) Run(ctx context.Context, c Cmd) (Result, error) {
	cmd := exec.CommandContext(ctx, c.Name, c.Args...)
	cmd.Cancel = func() error {
		// Set here, not above: a command that ends by itself keeps its output open for as long
		// as a slow reader, such as a pager, takes to read it. An installer keeps it too: apt
		// goes on after Ctrl-C, and losing its output could stop it halfway through a package.
		if !c.Console {
			cmd.WaitDelay = cancelledPipeWait
		}
		return cmd.Process.Kill()
	}
	cmd.Dir = c.Dir
	if !c.Console {
		hideWindow(cmd)
	}
	cmd.Stdin = c.Stdin
	if len(c.Env) > 0 || len(c.Unset) > 0 {
		env := os.Environ()
		for _, k := range c.Unset {
			env = slices.DeleteFunc(env, func(kv string) bool { return strings.EqualFold(strings.SplitN(kv, "=", 2)[0], k) })
		}
		cmd.Env = append(env, c.Env...)
	}
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	if c.Stdout != nil {
		cmd.Stdout = c.Stdout
	}
	if c.Stderr != nil {
		cmd.Stderr = c.Stderr
	}
	err := cmd.Run()
	res := Result{Stdout: out.String(), Stderr: errb.String()}
	if ctx.Err() != nil {
		return res, ctx.Err()
	}
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		res.Code = ee.ExitCode()
		return res, nil
	}
	return res, err
}
