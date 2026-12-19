package shellrisk

import (
	"path/filepath"
	"strings"
)

type outputOptions struct {
	flags, values, optional string
}

var fileWriters = map[string]outputOptions{
	"cp": {
		flags:    "-b -a -d -f -H -i -L -l -n -P -p -R -r -s -T -u -v -x --archive --force --interactive --link --no-clobber --no-dereference --dereference --parents --recursive --remove-destination --symbolic-link --no-target-directory --verbose --one-file-system",
		values:   "-S --suffix --no-preserve -t --target-directory",
		optional: "--backup --preserve --reflink --sparse --update",
	},
	"mv": {
		flags:    "-b -f -i -n -T -u -v --force --interactive --no-clobber --no-target-directory --strip-trailing-slashes --verbose",
		values:   "-S --suffix -t --target-directory",
		optional: "--backup --update",
	},
	"ln": {
		flags:    "-b -d -F -f -i -L -n -P -r -s -T -v --directory --force --interactive --logical --no-dereference --physical --relative --symbolic --no-target-directory --verbose",
		values:   "-S --suffix -t --target-directory",
		optional: "--backup",
	},
	"install": {
		flags:    "-b -C -c -D -d -p -s -T -v -Z --compare --directory --preserve-timestamps --strip --no-target-directory --verbose",
		values:   "-g --group -m --mode -o --owner -S --suffix --strip-program -t --target-directory",
		optional: "--backup --context",
	},
	"tee": {flags: "-a -i -p --append --ignore-interrupts", optional: "--output-error"},
	"touch": {
		flags:  "-a -c -f -h -m --no-create --no-dereference",
		values: "-d --date -r --reference -t --time",
	},
	"truncate": {
		flags:  "-c -o --no-create --io-blocks",
		values: "-r --reference -s --size",
	},
}

func (c *classifier) fileOutputs(name string, args []word) {
	if name == "dd" {
		for _, arg := range args {
			if path, ok := strings.CutPrefix(arg.text, "of="); ok {
				c.outputTarget(word{text: path})
			} else if path, ok := strings.CutPrefix(strings.TrimPrefix(arg.source, `"`), "of="); ok {
				c.outputTarget(word{source: path, dynamic: true})
			}
		}
		return
	}
	spec, ok := fileWriters[name]
	if !ok {
		return
	}

	var operands []word
	var target word
	var explicitDir, all, endOptions, noTargetDir bool
	all = option("tee touch truncate", name)
	for len(args) > 0 {
		if !endOptions {
			rest, ok := parseOptions(args, spec.flags+" --help --version", spec.values, spec.optional, func(flag string, value word) {
				switch flag {
				case "--":
					endOptions = true
				case "-t", "--target-directory":
					if option("cp mv ln install", name) {
						target, explicitDir = value, true
					}
				case "-T", "--no-target-directory":
					noTargetDir = true
				case "-d", "--directory":
					all = all || name == "install"
				}
			})
			if !ok {
				c.flag("unanalyzable")
				return
			}
			args = rest
		}
		if len(args) > 0 {
			operands, args = append(operands, args[0]), args[1:]
		}
	}
	switch {
	case all:
		for _, operand := range operands {
			c.outputTarget(operand)
		}
	case explicitDir:
		c.directoryOutputs(target, operands)
	case len(operands) >= 2:
		target = operands[len(operands)-1]
		if noTargetDir {
			c.outputTarget(target)
		} else {
			c.directoryOutputs(target, operands[:len(operands)-1])
		}
	case name == "ln" && len(operands) == 1:
		c.directoryOutputs(word{text: "."}, operands)
	}
}

func (c *classifier) directoryOutputs(dir word, sources []word) {
	c.outputTarget(dir)
	if dir.dynamic {
		return
	}
	// The last operand may be a directory. Check the resulting basenames
	// without relying on the state of the sandbox filesystem.
	for _, source := range sources {
		if !source.dynamic {
			c.outputTarget(word{text: filepath.Join(dir.text, filepath.Base(source.text))})
		}
	}
}
