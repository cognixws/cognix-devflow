// Package childenv builds environments for project commands.
package childenv

import "os"

// Project passes toolchain, locale and Git identity settings to project
// code. Extension credentials and unrelated process settings stay in flow.
func Project() []string {
	return selectEnv(
		"PATH", "HOME", "USER", "LOGNAME", "SHELL", "TMPDIR", "TMP", "TEMP",
		"SystemRoot", "USERPROFILE", "LOCALAPPDATA", "APPDATA", "PATHEXT",
		"LANG", "LANGUAGE", "LC_ALL", "LC_CTYPE", "TZ", "TERM",
		"XDG_CONFIG_HOME", "XDG_CACHE_HOME", "XDG_DATA_HOME",
		"GOCACHE", "GOMODCACHE", "GOPATH", "GOROOT", "GOTOOLCHAIN", "GOFLAGS",
		"GIT_AUTHOR_NAME", "GIT_AUTHOR_EMAIL", "GIT_COMMITTER_NAME", "GIT_COMMITTER_EMAIL",
		"SSH_AUTH_SOCK", "PICODE_CLOSE_MARKER",
	)
}

// Flow builds the environment for background check and close subprocesses.
func Flow() []string {
	return append(Project(), selectEnv("FLOW_TEST_AS_CLI")...)
}

func selectEnv(keys ...string) []string {
	env := make([]string, 0, len(keys))
	for _, key := range keys {
		if value, ok := os.LookupEnv(key); ok {
			env = append(env, key+"="+value)
		}
	}
	return env
}
