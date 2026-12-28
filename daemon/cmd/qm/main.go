// qm shows from a terminal what the local Quiltmesh daemon is doing. It only
// reads: no command here changes a setting, starts a download or runs a model.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"unicode"
)

const usage = `qm shows what Quiltmesh is doing on this computer.

Usage: qm <command> [--json] [--state-dir DIR]

  status               mode, sharing, disk and downloads
  capacity             how ready the shared models are
  doctor               look for common problems
  models [list]        models you can use
  models search TEXT   find models by name, family or tag
  models show ID       one model in detail
  downloads            downloads in progress and models on this computer
  settings show        what this computer shares, and its limits
  cache list           model pieces kept for other people
  version              the running daemon's version

--json prints one object: {"v":1,"command":"...","data":{...}}.
Exit codes: 0 ok, 1 failed, 2 wrong usage or settings, 3 Quiltmesh isn't running.
`

// jsonVersion changes when a field of the --json output is removed or changes
// its meaning.
const jsonVersion = 1

// result is what a command found: data for --json and text for people.
type result struct {
	data any
	text func(w io.Writer)
}

type command struct {
	name string
	args int // how many arguments follow the name
	run  func(ctx context.Context, c *client, args []string) (*result, error)
}

var commands = []command{
	{"status", 0, runStatus},
	{"capacity", 0, runCapacity},
	{"models", 0, runModels},
	{"models list", 0, runModels},
	{"models search", 1, runModelsSearch},
	{"models show", 1, runModelShow},
	{"downloads", 0, runDownloads},
	{"settings show", 0, runSettings},
	{"cache list", 0, runCache},
	{"version", 0, runVersion},
	{"doctor", 0, nil}, // reports a daemon that is not running itself
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	os.Exit(run(ctx, os.Args[1:], os.Stdout, os.Stderr))
}

func run(ctx context.Context, argv []string, stdout, stderr io.Writer) int {
	var asJSON bool
	var stateDir string
	fs := flag.NewFlagSet("qm", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fs.BoolVar(&asJSON, "json", false, "")
	fs.StringVar(&stateDir, "state-dir", "", "")
	// Flags may come before, between and after the words of a command.
	var words []string
	for rest := argv; ; {
		if err := fs.Parse(rest); errors.Is(err, flag.ErrHelp) {
			fmt.Fprint(stdout, usage)
			return 0
		} else if err != nil {
			fmt.Fprintf(stderr, "qm: %v\n", err)
			return exitUsage
		}
		if fs.NArg() == 0 {
			break
		}
		words = append(words, fs.Arg(0))
		rest = fs.Args()[1:]
	}
	if len(words) == 0 || len(words) == 1 && words[0] == "help" {
		fmt.Fprint(stdout, usage)
		return 0
	}
	cmd, args := findCommand(words)
	if cmd == nil {
		fmt.Fprintf(stderr, "qm: unknown command or wrong arguments: %s\nRun \"qm help\" for the commands.\n", printable(strings.Join(words, " ")))
		return exitUsage
	}
	code := 0
	res, err := func() (*result, error) {
		if stateDir == "" {
			var err error
			if stateDir, err = defaultStateDir(); err != nil {
				return nil, err
			}
		}
		if cmd.name == "doctor" {
			var res *result
			res, code = runDoctor(ctx, stateDir)
			return res, nil
		}
		c, err := connect(stateDir)
		if err != nil {
			return nil, err
		}
		return cmd.run(ctx, c, args)
	}()
	if err != nil {
		fmt.Fprintf(stderr, "qm: %s\n", printable(err.Error()))
		return exitCode(err)
	}
	if asJSON {
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		err = enc.Encode(map[string]any{"v": jsonVersion, "command": cmd.name, "data": res.data})
	} else {
		var b strings.Builder
		res.text(&b)
		_, err = io.WriteString(stdout, b.String())
	}
	if err != nil {
		return exitFailed
	}
	return code
}

func findCommand(words []string) (*command, []string) {
	for i := range commands {
		cmd := &commands[i]
		n := len(strings.Fields(cmd.name))
		if len(words) == n+cmd.args && strings.Join(words[:n], " ") == cmd.name {
			return cmd, words[n:]
		}
	}
	return nil, nil
}

// printable keeps text from a model list or a tracker from controlling the
// terminal.
func printable(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsPrint(r) {
			return r
		}
		return -1
	}, s)
}
