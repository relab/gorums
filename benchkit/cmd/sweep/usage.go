package main

import (
	_ "embed"
	"flag"
	"fmt"
	"io"
	"reflect"
	"strconv"
	"strings"
	"text/template"
)

// usageText is the help that sweep -h prints. It is a text/template: each
// {{flags "name" ...}} call prints the named flags of the flag set, with their
// usage and default, so the help cannot drift from the flag definitions.
//
//go:embed usage.txt
var usageText string

// internalFlags are set by sweep itself on a driver; the help omits them.
var internalFlags = []string{"driven", "ready-marker", "self-host"}

// usageWidth is the widest line that the help prints.
const usageWidth = 80

// printUsage writes the full help to w.
func printUsage(w io.Writer, fs *flag.FlagSet) error {
	tmpl, err := template.New("usage").Funcs(template.FuncMap{
		"flags": func(names ...string) (string, error) { return formatFlags(fs, names...) },
	}).Parse(usageText)
	if err != nil {
		return err
	}
	return tmpl.Execute(w, nil)
}

// shortUsage writes the synopsis that follows a flag parse error.
func shortUsage(w io.Writer) {
	fmt.Fprintln(w, "usage: sweep -hosts HOSTS [flags]; run 'sweep -h' for help")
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
	zero, ok := z.Interface().(flag.Value)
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
