package main

import (
	"io"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/open-cli-collective/codereview-cli/internal/config"
)

// Each persisted path needs a configuration surface. An empty flag denotes
// an editor or a positional argument. File-only settings have no command.
func TestInitConfigSurfaceInventoryMatchesSchema(t *testing.T) {
	type surface struct{ command, flag string }
	const profile = "config.profiles.<name>"
	inventory := map[string]surface{
		"config.data.keep_workbench":                                  {},
		"config.data.retention.enforcement":                           {"config retention set", "enforcement"},
		"config.data.retention.max_age":                               {"config retention set", "max-age"},
		"config.data.retention.max_age_days":                          {"config retention set", "max-age-days"},
		"config.llm_runtimes":                                         {"init", "llm-provider"},
		profile:                                                       {"init", "profile"},
		profile + ".agent_sources[]":                                  {"init", "agent-source"},
		profile + ".fast":                                             {},
		profile + ".hooks[].argv[]":                                   {},
		profile + ".hooks[].event":                                    {},
		profile + ".hooks[].on_dry_run":                               {},
		profile + ".hooks[].timeout":                                  {},
		profile + ".llm_runtime":                                      {"init", ""},
		profile + ".preflight.judge_config":                           {"config preflight judge set", ""},
		profile + ".repository_access":                                {"init", "git-host"},
		profile + ".review_policy.allow_self_approve":                 {"init", "allow-self-approve"},
		profile + ".review_policy.major_event":                        {"init", "major-event"},
		profile + ".review_policy.resolve_threads":                    {"init", "resolve-threads"},
		profile + ".reviewer.entity":                                  {"init", ""},
		profile + ".reviewer.github_app_installation.installation_id": {"init", ""},
		profile + ".reviewer.github_app_installation.mode":            {"init", ""},
		profile + ".reviewer.kind":                                    {"init", ""},
		"config.repository_access":                                    {"init", "git-host"},
		"config.repository_profiles[]":                                {"config route set", ""},
		"config.repository_profiles[].match.host":                     {"config route set", "host"},
		"config.repository_profiles[].match.namespace":                {"config route set", "namespace"},
		"config.repository_profiles[].match.repos[]":                  {"config route set", "repo"},
		"config.repository_profiles[].profile":                        {"config route set", "profile"},
		"config.reviewer_entities":                                    {"init", ""},
		"config.secrets.stores":                                       {"init", ""},
	}
	root, _ := buildRootCommand(strings.NewReader(""), io.Discard, io.Discard)
	var paths []string
	for path, entry := range inventory {
		paths = append(paths, path)
		if entry.command == "" {
			continue
		}
		cmd, args, err := root.Find(strings.Fields(entry.command))
		if err != nil || len(args) != 0 || !cmd.Runnable() {
			t.Errorf("%s: missing command %q", path, entry.command)
			continue
		}
		if entry.flag != "" && cmd.Flag(entry.flag) == nil {
			t.Errorf("%s: %s missing --%s", path, entry.command, entry.flag)
		}
	}
	slices.Sort(paths)
	if want := initSurfaceExpectedSchemaPaths(); !slices.Equal(paths, want) {
		t.Fatalf("config surface paths = %v, schema = %v", paths, want)
	}
}

func TestInitControlFlagsAreOptIn(t *testing.T) {
	root, _ := buildRootCommand(strings.NewReader(""), io.Discard, io.Discard)
	cmd, _, err := root.Find([]string{"init"})
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"non-interactive", "replace-profile"} {
		flag := cmd.Flags().Lookup(name)
		if flag == nil || flag.Value.Type() != "bool" || flag.DefValue != "false" || flag.Hidden {
			t.Errorf("init needs a visible opt-in --%s", name)
		}
	}
}

func initSurfaceExpectedSchemaPaths() []string {
	paths := configSchemaLeafPaths(reflect.TypeOf(config.File{}), "config")
	paths = append(paths,
		"config.repository_profiles[]",
		"config.profiles.<name>",
	)
	slices.Sort(paths)
	return paths
}

func configSchemaLeafPaths(typ reflect.Type, prefix string) []string {
	for typ.Kind() == reflect.Pointer {
		typ = typ.Elem()
	}

	if typ.Kind() == reflect.Struct {
		paths := []string{}
		for index := 0; index < typ.NumField(); index++ {
			field := typ.Field(index)
			if field.PkgPath != "" {
				continue
			}
			name := yamlFieldName(field)
			if name == "" {
				continue
			}
			next := prefix + "." + name
			if name == "profiles" && field.Type.Kind() == reflect.Map {
				paths = append(paths, configSchemaLeafPaths(field.Type.Elem(), next+".<name>")...)
				continue
			}
			paths = append(paths, configSchemaLeafPaths(field.Type, next)...)
		}
		return paths
	}

	if typ.Kind() == reflect.Slice {
		elem := typ.Elem()
		for elem.Kind() == reflect.Pointer {
			elem = elem.Elem()
		}
		if elem.Kind() == reflect.Struct {
			return configSchemaLeafPaths(elem, prefix+"[]")
		}
		return []string{prefix + "[]"}
	}

	if typ.Kind() == reflect.Map {
		return []string{prefix}
	}

	return []string{prefix}
}

func yamlFieldName(field reflect.StructField) string {
	tag := field.Tag.Get("yaml")
	name, _, _ := strings.Cut(tag, ",")
	if name == "-" {
		return ""
	}
	return name
}
