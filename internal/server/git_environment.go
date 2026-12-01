package server

import (
	"os"
	"runtime"
	"slices"
	"strconv"
	"strings"
)

func cleanRepositoryEnvironment() []string {
	return slices.DeleteFunc(os.Environ(), func(entry string) bool {
		name, _, _ := strings.Cut(entry, "=")
		if runtime.GOOS == "windows" {
			name = strings.ToUpper(name)
		}
		switch name {
		case "GIT_DIR", "GIT_WORK_TREE", "GIT_COMMON_DIR", "GIT_INDEX_FILE", "GIT_OBJECT_DIRECTORY", "GIT_ALTERNATE_OBJECT_DIRECTORIES":
			return true
		}
		return false
	})
}
func serverGitEnvironment(config ...[2]string) []string {
	env := append(cleanRepositoryEnvironment(), "LANGUAGE=C")
	if len(config) == 0 {
		env = append(env, "GIT_OPTIONAL_LOCKS=0")
	}
	count := 0
	if raw := os.Getenv("GIT_CONFIG_COUNT"); len(config) == 0 && raw != "" {
		n, err := strconv.Atoi(strings.TrimLeft(raw, refWhitespace))
		if err != nil || n < 0 {
			return env
		}
		count = n
	}
	add := func(key, value string) {
		index := strconv.Itoa(count)
		env = append(env, "GIT_CONFIG_KEY_"+index+"="+key, "GIT_CONFIG_VALUE_"+index+"="+value)
		count++
	}
	for _, entry := range config {
		add(entry[0], entry[1])
	}
	add("safe.bareRepository", "explicit")
	add("maintenance.auto", "false")
	add("gc.auto", "0")
	if len(config) == 0 && runtime.GOOS == "windows" {
		add("core.longpaths", "true")
	}
	return append(env, "GIT_CONFIG_COUNT="+strconv.Itoa(count))
}
