package main

import (
	"bytes"
	"errors"
	"flag"
	"testing"
)

func TestRunVersion(t *testing.T) {
	for _, arg := range []string{"--version", "-version"} {
		t.Run(arg, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			if err := run([]string{arg}, &stdout, &stderr); err != nil {
				t.Fatalf("run(%q) error = %v", arg, err)
			}
			if got, want := stdout.String(), "vela dev\n"; got != want {
				t.Errorf("stdout = %q, want %q", got, want)
			}
		})
	}
}

func TestRunWithoutFlags(t *testing.T) {
	var stdout, stderr bytes.Buffer
	if err := run(nil, &stdout, &stderr); err == nil {
		t.Fatal("run(nil) error = nil, want an error")
	}
	if stdout.Len() != 0 {
		t.Errorf("stdout = %q, want empty", stdout.String())
	}
}

func TestRunUnknownFlag(t *testing.T) {
	var stdout, stderr bytes.Buffer
	err := run([]string{"--nope"}, &stdout, &stderr)
	if err == nil || errors.Is(err, flag.ErrHelp) {
		t.Fatalf("run(--nope) error = %v, want a parse error", err)
	}
}
