package main

import (
	"errors"
	"flag"
	"fmt"
	"os"
	"slices"
	"strings"
)

// command is one box command or subcommand. A command runs args itself (run)
// or hands them to one of its subcommands (subs); a subcommand named "" runs
// when none is given. Help is the same for all of them: box <команда> help,
// -h and --help anywhere among the flags print usage (a subcommand without
// its own prints its parent's).
type command struct {
	name  string
	usage string
	run   func(args []string) error
	subs  []command
}

// exec runs c with the arguments after its name; path is how the user called
// it ("box service add"), for the errors.
func (c command) exec(path string, args []string) error {
	if len(args) > 0 && isHelp(args[0]) {
		fmt.Print(c.usage)
		return nil
	}
	if c.subs == nil {
		err := c.run(args)
		if errors.Is(err, flag.ErrHelp) {
			fmt.Print(c.usage)
			return nil
		}
		return err
	}
	// box tools --x goes to the default subcommand: a flag is not a subcommand's name.
	name := ""
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		name, args = args[0], args[1:]
	}
	sub, ok := findCommand(c.subs, name)
	switch {
	case !ok && name == "":
		fmt.Fprint(os.Stderr, c.usage)
		return fmt.Errorf("%s: нужна подкоманда", path)
	case !ok:
		return unknownCommand(path, name, c.subs)
	}
	if sub.usage == "" {
		sub.usage = c.usage
	}
	return sub.exec(strings.TrimSpace(path+" "+name), args)
}

func findCommand(cmds []command, name string) (command, bool) {
	i := slices.IndexFunc(cmds, func(c command) bool { return c.name == name })
	if i < 0 {
		return command{}, false
	}
	return cmds[i], true
}

func isHelp(arg string) bool {
	return arg == "help" || arg == "-h" || arg == "-help" || arg == "--help"
}

// commandNames are the names a person types: the default subcommand ("") and
// the internal ones (__session) are left out.
func commandNames(cmds []command) []string {
	var names []string
	for _, c := range cmds {
		if c.name != "" && !strings.HasPrefix(c.name, "__") {
			names = append(names, c.name)
		}
	}
	return names
}

func unknownCommand(path, name string, cmds []command) error {
	msg := fmt.Sprintf("нет команды %s %s", path, name)
	if s := suggest(name, commandNames(cmds)); s != "" {
		msg += fmt.Sprintf("; возможно, %s %s?", path, s)
	}
	return fmt.Errorf("%s (справка: %s help)", msg, path)
}

// noArgs runs a command that takes no arguments; a stray one is an error, not ignored.
func noArgs(f func() error) func([]string) error {
	return func(args []string) error {
		if _, err := parseFlags(flag.NewFlagSet("", flag.ContinueOnError), args, 0); err != nil {
			return err
		}
		return f()
	}
}

// oneName runs a command that takes exactly one name: box service rm <имя>.
func oneName(usage string, f func(string) error) func([]string) error {
	return func(args []string) error {
		name, err := nameAndFlags(flag.NewFlagSet("", flag.ContinueOnError), args, usage)
		if err != nil {
			return err
		}
		return f(name)
	}
}

// parseFlags parses the flags of fs wherever they stand among args, so that
// box ~/p --docker and box ask "вопрос" -d mean the same as with the flags
// first. "--" ends the flags: what follows is positional. It returns the
// positional arguments and refuses more than max of them (-1: any number).
// -h and --help return flag.ErrHelp, which command.exec turns into the usage.
func parseFlags(fs *flag.FlagSet, args []string, max int) ([]string, error) {
	var pos []string
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			pos = append(pos, args[i+1:]...)
			break
		}
		if len(a) < 2 || a[0] != '-' {
			pos = append(pos, a)
			continue
		}
		name, value, hasValue := strings.Cut(strings.TrimPrefix(a[1:], "-"), "=")
		f := fs.Lookup(name)
		if f == nil {
			if name == "h" || name == "help" {
				return nil, flag.ErrHelp
			}
			return nil, unknownFlag(fs, name)
		}
		if !hasValue {
			if b, ok := f.Value.(interface{ IsBoolFlag() bool }); ok && b.IsBoolFlag() {
				value = "true"
			} else if i++; i < len(args) {
				value = args[i]
			} else {
				return nil, fmt.Errorf("флагу %s нужно значение", flagName(name))
			}
		}
		if err := fs.Set(name, value); err != nil {
			return nil, fmt.Errorf("%s %q: %s", flagName(name), value, flagError(err))
		}
	}
	if max >= 0 && len(pos) > max {
		return nil, fmt.Errorf("лишний аргумент %q", pos[max])
	}
	return pos, nil
}

// nameAndFlags parses `<имя> [флаги]` (box tools add jq --url …): exactly one
// positional argument, in any place among the flags.
func nameAndFlags(fs *flag.FlagSet, args []string, usage string) (string, error) {
	pos, err := parseFlags(fs, args, -1)
	if err != nil {
		return "", err
	}
	if len(pos) != 1 {
		return "", errors.New("использование: " + usage)
	}
	return pos[0], nil
}

func flagName(name string) string {
	if len(name) == 1 {
		return "-" + name
	}
	return "--" + name
}

func unknownFlag(fs *flag.FlagSet, name string) error {
	var names []string
	fs.VisitAll(func(f *flag.Flag) { names = append(names, f.Name) })
	msg := "нет флага " + flagName(name)
	if s := suggest(name, names); s != "" {
		msg += "; возможно, " + flagName(s) + "?"
	}
	return errors.New(msg)
}

// flagError puts the errors of the flag package's own values (int, bool,
// duration) into words; those of box's values (--port, --mount) say it already.
func flagError(err error) string {
	switch err.Error() {
	case "parse error":
		return "не то значение"
	case "value out of range":
		return "слишком большое число"
	}
	return err.Error()
}

// suggest returns the name closest to a mistyped word (sevice → service), or
// "" when none is close enough to be a typo: at most two edits, and no more
// than half of the word.
func suggest(word string, names []string) string {
	best, bestD := "", 3
	limit := len([]rune(word)) / 2
	for _, n := range names {
		if d := levenshtein(word, n); d < bestD && d <= limit {
			best, bestD = n, d
		}
	}
	return best
}

// levenshtein is the edit distance between a and b in runes.
func levenshtein(a, b string) int {
	ra, rb := []rune(a), []rune(b)
	prev := make([]int, len(rb)+1)
	cur := make([]int, len(rb)+1)
	for j := range prev {
		prev[j] = j
	}
	for i := 1; i <= len(ra); i++ {
		cur[0] = i
		for j := 1; j <= len(rb); j++ {
			cost := 1
			if ra[i-1] == rb[j-1] {
				cost = 0
			}
			cur[j] = min(prev[j]+1, cur[j-1]+1, prev[j-1]+cost)
		}
		prev, cur = cur, prev
	}
	return prev[len(rb)]
}
