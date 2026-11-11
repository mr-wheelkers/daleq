package project

import "strings"

// A committed .daleq.toml comes with the repository, so it must not choose which code a job runs: the command an
// agent submits (and the user approves, and the deny-rule check reads) has to mean what it says. These variables
// would let the file take over any command from the checkout, even `git status`, so only the user's own
// .daleq.local.toml or the job itself (--env, MCP env) may set them. Names compare in upper case on every OS: on
// Windows the environment ignores case, and elsewhere refusing `path` costs nothing.

const (
	whyLookup  = "it decides which program a command name runs"
	whyHook    = "shells, git and other tools run commands or startup files named by it"
	whyConfig  = "tools read their configuration, including commands to run, from under it"
	whyLoader  = "the dynamic loader injects libraries named by it into every program"
	whyRuntime = "a language runtime or toolchain loads code or options from it"
)

var refusedNames = map[string]string{}

func init() {
	for why, names := range map[string]string{
		whyLookup: "PATH PATHEXT COMSPEC SHELL PSMODULEPATH",
		whyHook: "BASH_ENV ENV SHELLOPTS BASHOPTS PROMPT_COMMAND ZDOTDIR EDITOR VISUAL PAGER MANPAGER LESSOPEN " +
			"LESSCLOSE BROWSER SSH_ASKPASS SUDO_ASKPASS",
		whyConfig: "HOME USERPROFILE HOMEDRIVE HOMEPATH XDG_CONFIG_HOME XDG_CONFIG_DIRS APPDATA LOCALAPPDATA",
		whyRuntime: "NODE_PATH PYTHONPATH PYTHONHOME PYTHONSTARTUP PYTHONUSERBASE PYTHONEXECUTABLE PYTHONWARNINGS " +
			"PYTHONBREAKPOINT PYTHONPLATLIBDIR PYTEST_ADDOPTS PYTEST_PLUGINS RUBYOPT RUBYLIB PERL5OPT PERL5LIB " +
			"PERLLIB PERL5DB CLASSPATH DOTNET_STARTUP_HOOKS DOTNET_ADDITIONAL_DEPS DOTNET_ROOT LUA_INIT LUA_PATH " +
			"LUA_CPATH PHPRC PHP_INI_SCAN_DIR GOFLAGS GOENV GOROOT GOTOOLCHAIN",
	} {
		for _, n := range strings.Fields(names) {
			refusedNames[n] = why
		}
	}
}

var refusedPrefixes = []struct{ prefix, why string }{
	{"LD_", whyLoader},
	{"DYLD_", whyLoader},
	{"GIT_", whyHook}, // GIT_SSH_COMMAND, GIT_CONFIG_*, GIT_EXEC_PATH, GIT_DIR, …: refuse the family
	{"NPM_CONFIG_", whyConfig},
	{"CORECLR_", whyRuntime},
	{"COR_", whyRuntime},
}

// NODE_OPTIONS, JAVA_TOOL_OPTIONS, _JAVA_OPTIONS, JDK_JAVA_OPTIONS, MAVEN_OPTS, GRADLE_OPTS, …
var refusedSuffixes = []string{"_OPTIONS", "_OPTS"}

// refused says why a committed .daleq.toml may not set name, or "" when it may.
func refused(name string) string {
	up := strings.ToUpper(name)
	if why, ok := refusedNames[up]; ok {
		return why
	}
	for _, p := range refusedPrefixes {
		if strings.HasPrefix(up, p.prefix) {
			return p.why
		}
	}
	for _, s := range refusedSuffixes {
		if strings.HasSuffix(up, s) {
			return "runtimes and build tools take command-line options, including code to load, from it"
		}
	}
	return ""
}
