package main

import (
	"fmt"
	"os"
	"strconv"
	"strings"
	"unicode"

	"github.com/mattn/go-isatty"
)

// colorConfig holds ANSI color codes used for terminal output. When colorization
// is disabled, all fields are empty strings, so formatting code emits no escape
// sequences without any branching at call sites.
type colorConfig struct {
	green      string
	lightGreen string
	red        string
	lightRed   string
	yellow     string
	magenta    string
	reset      string
}

// newColorConfig returns a colorConfig populated with ANSI codes when enabled
// is true, or a zero-value config (all empty strings) when disabled.
func newColorConfig(enabled bool) colorConfig {
	if !enabled {
		return colorConfig{}
	}
	return colorConfig{
		green:      "\033[32m",
		lightGreen: "\033[32;1m",
		red:        "\033[31m",
		lightRed:   "\033[31;1m",
		yellow:     "\033[33m",
		magenta:    "\033[35m",
		reset:      "\033[0m",
	}
}

// isTerminal reports whether fd is a terminal, including the MSYS2 / Cygwin
// pty used by Git Bash (mintty), which isatty.IsTerminal does not recognize.
func isTerminal(fd uintptr) bool {
	return isatty.IsTerminal(fd) || isatty.IsCygwinTerminal(fd)
}

// noColorSet reports whether NO_COLOR asks to disable color. Per
// https://no-color.org it counts only when present and not an empty string.
func noColorSet() bool {
	return os.Getenv("NO_COLOR") != ""
}

// pluralize returns "<n> <singular>" when n is 1 and "<n> <plural>"
// otherwise.
func pluralize(n int, singular, plural string) string {
	if n == 1 {
		return fmt.Sprintf("%d %s", n, singular)
	}
	return fmt.Sprintf("%d %s", n, plural)
}

// sanitizeForTerminal makes text that came from a server safe to print: control
// characters (C0 including ESC, DEL and C1) are shown as Go escapes such as
// \x1b, so a response can't move the cursor, recolor or erase what the terminal
// shows. Line breaks and tabs are kept, and so is every other character, so an
// ordinary message reads as it was sent. Bytes that aren't valid UTF-8 become
// U+FFFD.
func sanitizeForTerminal(s string) string {
	s = strings.ReplaceAll(s, "\r\n", "\n")
	var b strings.Builder
	for _, r := range s {
		if unicode.IsControl(r) && r != '\n' && r != '\t' {
			quoted := strconv.QuoteRune(r)
			b.WriteString(quoted[1 : len(quoted)-1])
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

func verboseLog(cfg runConfig, cmd string, args []string) {
	if cfg.verbose {
		msg := fmt.Sprintf("$ %s %s", cmd, strings.Join(args, " "))
		if cfg.stderrColors.magenta != "" {
			msg = fmt.Sprintf("%s%s%s", cfg.stderrColors.magenta, msg, cfg.stderrColors.reset)
		}
		fmt.Fprintln(os.Stderr, msg)
	}
}

// colorizeOutput resolves whether a single output stream should be colorized.
// isTerminal reports whether that stream is a terminal and noColor whether the
// NO_COLOR environment variable (https://no-color.org) is set to a non-empty
// value. run() calls it once per stream, so each is decided independently.
//
//   - "always": colorize regardless of isTerminal and noColor.
//   - "never":  never colorize.
//   - "auto":   colorize only when the stream is a terminal and NO_COLOR is
//     unset.
func colorizeOutput(flag string, isTerminal, noColor bool) bool {
	switch flag {
	case "always":
		return true
	case "never":
		return false
	default:
		// "auto" and any unrecognized value behave the same; run() rejects
		// unknown values before reaching here.
		return isTerminal && !noColor
	}
}

func printError(colors colorConfig, format string, args ...any) {
	fmt.Fprintf(os.Stderr, "%s%s%s\n", colors.lightRed, fmt.Sprintf(format, args...), colors.reset)
}

// printWarning prints "warning: <message>" to stderr, in yellow when colors
// are enabled.
func printWarning(cfg runConfig, format string, args ...any) {
	cfg.report.warned = true
	fmt.Fprintf(os.Stderr, "%swarning: %s%s\n", cfg.stderrColors.yellow, fmt.Sprintf(format, args...), cfg.stderrColors.reset)
}

// printChange prints a branch update, deletion or switch to stdout, or what
// --dry-run would do.
func printChange(cfg runConfig, format string, args ...any) {
	cfg.report.changed = true
	fmt.Printf(format, args...)
}

// printNotice prints "note: <message>" to stderr, with or without --verbose.
// It is for something the user should know about but need not act on, so
// unlike a warning it is not colored.
func printNotice(format string, args ...any) {
	fmt.Fprintf(os.Stderr, "note: %s\n", fmt.Sprintf(format, args...))
}

// printVerboseNote is printNotice with --verbose only: details such as why a
// branch was skipped or a lookup fell back.
func printVerboseNote(cfg runConfig, format string, args ...any) {
	if cfg.verbose {
		printNotice(format, args...)
	}
}
