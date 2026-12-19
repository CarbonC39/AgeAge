package shellrisk

import (
	"path/filepath"
	"regexp"
	"slices"
	"strings"
)

type commandRule struct {
	program func(string) bool
	reason  string
	matches func(*classifier, []word, bool) bool
}

var commandRules = []commandRule{
	{programs("eval source . alias trap"), "unanalyzable", always},
	{programs("enable"), "unanalyzable", withFlags("f", "")},
	{programs("bind"), "unanalyzable", withFlags("x", "")},
	{programs("complete"), "unanalyzable", withFlags("C", "")},
	{programs("vi vim nvim ex view"), "editor command execution", editor},
	{programs("awk gawk mawk nawk"), "inline code", awkScript},
	{programs("sed"), "inline code", sedScript},
	{programs("dd shred wipefs fdisk sfdisk parted truncate"), "disk or file data modification", always},
	{func(name string) bool { return strings.HasPrefix(name, "mkfs") }, "filesystem creation", always},
	{programs("sudo su doas pkexec"), "privilege change", always},
	{programs("kill pkill killall"), "process signaling", always},
	{programs("systemctl service shutdown reboot poweroff crontab mount umount"), "system administration", always},
	{programs("ssh scp sftp nc ncat socat"), "remote access or raw network connection", always},
	{programs("rm"), "rm (recursive/force delete or broad target)", rm},
	{programs("chmod chown chgrp"), "recursive permissions or ownership change", withFlags("R", "--recursive")},
	{programs("git"), "destructive git operation or push", git},
	{programs("rsync"), "remote rsync", remoteRsync},
	{programs("curl"), "HTTP upload or write request", upload("TdF", "X", "AbCceHKonoptuUwymz")},
	{programs("wget"), "HTTP upload or write request", upload("", "", "aBDegiklnNoOPQRStTUXY")},
	{programs("npm"), "npm publish", subcommand("publish")},
	{programs("docker podman"), "container removal, prune, or privileged run", container},
	{pythonProgram.MatchString, "unanalyzable", interpreter("c", true)},
	{programs("perl"), "unanalyzable", interpreter("eE", true)},
	{programs("node nodejs"), "unanalyzable", interpreter("ep", false)},
	{programs("ruby"), "unanalyzable", interpreter("e", false)},
	{programs("mv"), "mv targets a writable mount root", move},
}

var pythonProgram = regexp.MustCompile(`^python([0-9]+(\.[0-9]+)?)?$`)

func programs(names string) func(string) bool {
	return func(name string) bool { return option(names, name) }
}

func always(*classifier, []word, bool) bool { return true }

func withFlags(short, long string) func(*classifier, []word, bool) bool {
	return func(_ *classifier, args []word, _ bool) bool { return hasFlags(args, short, long) }
}

func hasFlags(args []word, short, long string) bool {
	for _, arg := range args {
		switch {
		case arg.dynamic:
			return true
		case arg.text == "--":
			return false
		case strings.HasPrefix(arg.text, "--"):
			name, _, _ := strings.Cut(arg.text, "=")
			if option(long, name) {
				return true
			}
		case strings.HasPrefix(arg.text, "-"):
			if strings.ContainsAny(arg.text[1:], short) {
				return true
			}
		}
	}
	return false
}

func rm(_ *classifier, args []word, _ bool) bool {
	return hasFlags(args, "rRf", "--recursive --force") || slices.ContainsFunc(args, func(arg word) bool {
		return arg.dynamic || filepath.IsAbs(arg.text) && filepath.Clean(arg.text) == "/" ||
			slices.Contains(strings.Split(arg.text, "/"), "..")
	})
}

func git(c *classifier, args []word, _ bool) bool {
	args, ok := skipOptions(args, "-p --paginate -P --no-pager -v --version -h --help --bare --no-replace-objects --no-optional-locks",
		"-C --git-dir --work-tree --namespace", "")
	if !ok {
		c.flag("unanalyzable")
		return false
	}
	if len(args) == 0 {
		return false
	}
	rest := args[1:]
	switch args[0].text {
	case "config":
		c.gitConfig(rest)
	case "push", "restore", "rebase", "filter-branch":
		return true
	case "reset":
		return hasFlags(rest, "", "--hard")
	case "clean":
		return hasFlags(rest, "f", "--force")
	case "checkout":
		return slices.ContainsFunc(rest, func(arg word) bool { return arg.dynamic || arg.text == "--" })
	case "branch":
		return hasFlags(rest, "D", "")
	case "stash":
		rest, ok := skipOptions(rest, "-q --quiet", "", "")
		return !ok || len(rest) > 0 && option("drop clear", rest[0].text)
	}
	return false
}

func remoteRsync(_ *classifier, args []word, _ bool) bool {
	return slices.ContainsFunc(args, func(arg word) bool {
		path, _, _ := strings.Cut(arg.text, ":")
		return arg.dynamic || len(path) < len(arg.text) && !strings.Contains(path, "/") || strings.HasPrefix(arg.text, "rsync://")
	})
}

func upload(bodyFlags, methodFlag, valueFlags string) func(*classifier, []word, bool) bool {
	return func(_ *classifier, args []word, _ bool) bool {
		for i := 0; i < len(args); i++ {
			arg := args[i]
			if arg.dynamic {
				return true
			}
			if arg.text == "--" {
				return false
			}
			if strings.HasPrefix(arg.text, "--") {
				name, value, attached := strings.Cut(arg.text, "=")
				switch {
				case strings.HasPrefix(name, "--data"),
					option("--upload-file --form --form-string --post-data --post-file --body-data --body-file --json", name):
					return true
				case option("--request --method", name):
					if !attached && i+1 < len(args) {
						i++
						value = args[i].text
					}
					if args[i].dynamic || writesHTTP(value) {
						return true
					}
				}
				continue
			}
			if !strings.HasPrefix(arg.text, "-") {
				continue
			}
			for j := 1; j < len(arg.text); j++ {
				flag := arg.text[j : j+1]
				switch {
				case strings.Contains(bodyFlags, flag):
					return true
				case flag == methodFlag:
					value := arg.text[j+1:]
					if value == "" && i+1 < len(args) {
						i++
						value = args[i].text
					}
					if args[i].dynamic || writesHTTP(value) {
						return true
					}
				case strings.Contains(valueFlags, flag):
					if j+1 == len(arg.text) && i+1 < len(args) {
						i++
						if args[i].dynamic {
							return true
						}
					}
				default:
					continue
				}
				break
			}
		}
		return false
	}
}

func writesHTTP(method string) bool {
	return option("POST PUT DELETE PATCH", strings.ToUpper(method))
}

func subcommand(name string) func(*classifier, []word, bool) bool {
	return func(_ *classifier, args []word, _ bool) bool {
		rest, ok := skipOptions(args, "-g --global -s --silent --dry-run -v --version -h --help",
			"--prefix --workspace -w --registry --userconfig --loglevel", "")
		return !ok || len(rest) > 0 && rest[0].text == name
	}
}

func container(_ *classifier, args []word, _ bool) bool {
	args, ok := skipOptions(args, "-D --debug -v --version -h --help --tls --tlsverify --remote",
		"-H --host -c --context --config -l --log-level --tlscacert --tlscert --tlskey --connection --url", "")
	if !ok {
		return true
	}
	if len(args) == 0 {
		return false
	}
	if args[0].text == "system" {
		return len(args) > 1 && (args[1].dynamic || args[1].text == "prune")
	}
	if option("container image network pod secret volume", args[0].text) {
		args = args[1:]
		if len(args) == 0 {
			return false
		}
	}
	return args[0].dynamic || args[0].text == "rm" ||
		args[0].text == "run" && hasFlags(args[1:], "", "--privileged")
}

func interpreter(inline string, readsPipe bool) func(*classifier, []word, bool) bool {
	return func(_ *classifier, args []word, piped bool) bool {
		return readsPipe && piped || hasFlags(args, inline, "--eval --print") ||
			readsPipe && (len(args) == 0 || slices.Contains(args, word{text: "-"}))
	}
}

func move(c *classifier, args []word, _ bool) bool {
	if len(args) < 2 || len(c.WritableRoots) == 0 {
		return false
	}
	for _, arg := range args {
		if arg.dynamic {
			return true
		}
	}
	dest := args[len(args)-1].text
	for i, arg := range args {
		switch {
		case strings.HasPrefix(arg.text, "--target-directory="):
			dest = strings.TrimPrefix(arg.text, "--target-directory=")
		case arg.text == "-t" || arg.text == "--target-directory":
			if i+1 < len(args) {
				dest = args[i+1].text
			}
		case strings.HasPrefix(arg.text, "-t"):
			dest = arg.text[2:]
		}
	}
	if !filepath.IsAbs(dest) {
		// A relative destination can be affected by an earlier cd or wrapper.
		if dest == "." || dest == ".." || strings.HasPrefix(dest, "../") {
			return true
		}
		for _, root := range c.WritableRoots {
			if filepath.Base(dest) == filepath.Base(root) {
				return true
			}
		}
		dest = filepath.Join(c.WorkDir, dest)
	}
	dest = filepath.Clean(dest)
	for _, root := range c.WritableRoots {
		if dest == root || dest == filepath.Dir(root) && slices.ContainsFunc(args, func(arg word) bool {
			return filepath.Base(arg.text) == filepath.Base(root)
		}) {
			return true
		}
	}
	return false
}

func (c *classifier) gitConfig(args []word) {
	const flags = "-l --list --get --get-all --get-regexp --get-urlmatch --get-colorbool " +
		"--global --system --local --worktree --includes --no-includes --show-origin --show-scope " +
		"-z --null --name-only --fixed-value --add --replace-all --unset --unset-all --rename-section " +
		"--remove-section --bool --int --bool-or-int --bool-or-str --path --expiry-date -h"
	const values = "-f --file --blob -t --type --get-color --default"
	editing, reading, writing := false, false, false
	rest, ok := scanOptions(args, flags+" -e --edit", values, func(name string, _ word) {
		editing = editing || option("-e --edit", name)
		writing = writing || option("--add --replace-all --unset --unset-all --rename-section --remove-section", name)
		reading = reading || option("-l --list --get --get-all --get-regexp --get-urlmatch --get-color --get-colorbool", name)
	})
	if !ok || len(rest) > 0 && rest[0].dynamic {
		c.flag("unanalyzable")
		return
	}
	if len(rest) > 0 {
		switch rest[0].text {
		case "get", "list":
			return
		case "edit":
			editing = true
		case "set", "unset", "rename-section", "remove-section":
			writing = true
			rest, ok = scanOptions(rest[1:], flags+" --all --append", values+" --value", nil)
			if !ok {
				c.flag("unanalyzable")
				return
			}
		}
	}
	if editing || !reading && (writing || len(rest) > 1) && len(rest) > 0 && executableGitKey(rest[0].text) {
		c.flag("git config can execute commands")
	}
}

func executableGitKey(key string) bool {
	key = strings.ToLower(key)
	section, _, _ := strings.Cut(key, ".")
	return option("alias diff filter uploadpack protocol pager merge gpg include includeif submodule", section) ||
		option("core.sshcommand core.pager core.editor core.hookspath core.fsmonitor core.askpass sequence.editor interactive.difffilter", key) ||
		strings.HasSuffix(key, ".helper") ||
		section == "remote" && (strings.HasSuffix(key, ".uploadpack") || strings.HasSuffix(key, ".receivepack"))
}

func editor(_ *classifier, args []word, _ bool) bool {
	for _, arg := range args {
		if arg.dynamic {
			return true
		}
		if arg.text == "--" {
			return false
		}
		if strings.HasPrefix(arg.text, "+") {
			return true
		}
	}
	return hasFlags(args, "cS", "--cmd")
}
