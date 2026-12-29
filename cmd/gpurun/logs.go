package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"strings"

	"gpurun/internal/events"
)

var levelRank = map[string]int{"debug": 0, "info": 1, "warn": 2, "error": 3}

// cmdLogs lists log files, or prints one (optionally filtered) as JSON lines.
func cmdLogs(args []string, stdout, stderr io.Writer) int {
	fl := flag.NewFlagSet("logs", flag.ContinueOnError)
	fl.SetOutput(stderr)
	dir := fl.String("dir", "", "log directory (default ~/.gpurun/logs)")
	types := fl.String("type", "", "comma-separated event types to show (e.g. guest_log,run_end)")
	level := fl.String("level", "", "minimum level for guest_log events: debug|info|warn|error")
	if err := fl.Parse(args); err != nil {
		return 2
	}
	d := *dir
	if d == "" {
		var err error
		if d, err = events.DefaultDir(); err != nil {
			fmt.Fprintf(stderr, "gpurun: %v\n", err)
			return 1
		}
	}
	minLevel := -1
	if *level != "" {
		r, ok := levelRank[*level]
		if !ok {
			fmt.Fprintf(stderr, "gpurun: unknown level %q\n", *level)
			return 2
		}
		minLevel = r
	}
	want := map[string]bool{}
	for _, t := range strings.Split(*types, ",") {
		if t = strings.TrimSpace(t); t != "" {
			want[t] = true
		}
	}

	files, err := events.List(d)
	if fl.NArg() == 0 {
		if err != nil {
			fmt.Fprintf(stderr, "gpurun: %v\n", err)
			return 1
		}
		for _, f := range files {
			fmt.Fprintf(stdout, "%s  %8d  %s\n", f.ModTime.Format("2006-01-02 15:04:05"), f.Size, f.Path)
		}
		return 0
	}
	path := fl.Arg(0)
	if path == "latest" {
		if err != nil || len(files) == 0 {
			fmt.Fprintf(stderr, "gpurun: no logs in %s\n", d)
			return 1
		}
		path = files[0].Path
	}

	filtered := len(want) > 0 || minLevel >= 0
	err = events.Read(path, func(line []byte) bool {
		if filtered {
			var h struct {
				Type  string `json:"type"`
				Level string `json:"level"`
			}
			if json.Unmarshal(line, &h) != nil {
				return true
			}
			if len(want) > 0 && !want[h.Type] {
				return true
			}
			if minLevel >= 0 && h.Type == "guest_log" && levelRank[h.Level] < minLevel {
				return true
			}
		}
		stdout.Write(line)
		stdout.Write([]byte{'\n'})
		return true
	})
	switch {
	case errors.Is(err, events.ErrTruncated):
		fmt.Fprintf(stderr, "gpurun: warning: %v\n", err)
		return 0
	case err != nil:
		fmt.Fprintf(stderr, "gpurun: %v\n", err)
		return 1
	}
	return 0
}
