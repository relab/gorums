package main

import (
	"embed"
	"flag"
	"fmt"
	"io"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"text/template"
)

// helpFiles holds the help texts: sweep.txt for 'sweep help', one file per
// command, and one file per topic. A command's help is a text/template: each
// {{flags "name" ...}} call prints the named flags of the command's flag set,
// with their usage and default, so the help cannot drift from the flag
// definitions.
//
//go:embed help/*.txt
var helpFiles embed.FS

// helpTopics are the help topics other than the commands.
var helpTopics = []string{"binary", "hosts"}

// internalFlags are set by sweep itself on a driver; the help omits them.
var internalFlags = []string{"driven", "ready-marker", "self-host"}

// usageWidth is the widest line that the help prints.
const usageWidth = 80

// printHelp writes the help that 'sweep help [topic]' asks for to w. It
// returns errHelpShown, or a usage error for an unknown topic.
func printHelp(w io.Writer, args []string) error {
	if len(args) > 1 {
		return usageErrorf("", "help takes at most one topic")
	}
	if len(args) == 0 {
		return executeHelp(w, "sweep", template.FuncMap{"commands": commandList})
	}
	if cmd, ok := lookupCommand(args[0]); ok {
		return printCommandHelp(w, cmd)
	}
	if slices.Contains(helpTopics, args[0]) {
		return executeHelp(w, args[0], nil)
	}
	return usageErrorf("", "unknown help topic %q", args[0])
}

// printCommandHelp writes the help of cmd to w, and returns errHelpShown.
func printCommandHelp(w io.Writer, cmd command) error {
	fs := newFlagSet(cmd, newConfig(), &inputs{})
	return executeHelp(w, cmd.name, template.FuncMap{
		"flags": func(names ...string) (string, error) { return formatFlags(fs, names...) },
	})
}

// executeHelp writes the help file name.txt, executed as a template with
// funcs, to w. It returns errHelpShown on success.
func executeHelp(w io.Writer, name string, funcs template.FuncMap) error {
	text, err := helpFiles.ReadFile("help/" + name + ".txt")
	if err != nil {
		return err
	}
	tmpl, err := template.New(name).Funcs(funcs).Parse(string(text))
	if err != nil {
		return err
	}
	if err := tmpl.Execute(w, nil); err != nil {
		return err
	}
	return errHelpShown
}

// commandList formats the command list of 'sweep help'.
func commandList() string {
	lines := make([]string, 0, len(commands))
	for _, cmd := range commands {
		lines = append(lines, fmt.Sprintf("  %-9s %s", cmd.name, cmd.summary))
	}
	return strings.Join(lines, "\n")
}

// formatFlags formats the named flags in the layout of
// [flag.FlagSet.PrintDefaults], with the usage wrapped to [usageWidth]. It
// returns an error for a name that fs does not define.
func formatFlags(fs *flag.FlagSet, names ...string) (string, error) {
	const indent = "        "
	lines := make([]string, 0, 2*len(names))
	for _, name := range names {
		f := fs.Lookup(name)
		if f == nil {
			return "", fmt.Errorf("help lists undefined flag -%s", name)
		}
		argName, usage := flag.UnquoteUsage(f)
		line := "  -" + f.Name
		if argName != "" {
			line += " " + argName
		}
		lines = append(lines, line)
		if !isZeroValue(f) {
			def := f.DefValue
			if g, ok := f.Value.(flag.Getter); ok {
				if _, ok := g.Get().(string); ok {
					def = strconv.Quote(def)
				}
			}
			usage += " (default " + def + ")"
		}
		lines = append(lines, wrap(usage, indent, usageWidth)...)
	}
	return strings.Join(lines, "\n"), nil
}

// isZeroValue reports whether f's default is the zero value of its type,
// which the help omits, as [flag.FlagSet.PrintDefaults] does. A list flag's
// zero value is the empty list, so a default list of one zero is shown.
func isZeroValue(f *flag.Flag) bool {
	typ := reflect.TypeOf(f.Value)
	var z reflect.Value
	if typ.Kind() == reflect.Pointer {
		z = reflect.New(typ.Elem())
	} else {
		z = reflect.Zero(typ)
	}
	zero, ok := reflect.TypeAssert[flag.Value](z)
	return ok && f.DefValue == zero.String()
}

// wrap splits text into lines of at most width runes, each prefixed by
// indent. A word longer than the line gets a line of its own.
func wrap(text, indent string, width int) []string {
	var lines []string
	line := indent
	for word := range strings.FieldsSeq(text) {
		if line != indent && len([]rune(line))+1+len([]rune(word)) > width {
			lines = append(lines, line)
			line = indent
		}
		if line != indent {
			line += " "
		}
		line += word
	}
	return append(lines, line)
}
