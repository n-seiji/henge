package codex

import (
	"errors"
	"fmt"
	"log"
	"maps"
	"math"
	"os"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/BurntSushi/toml"

	"github.com/n-seiji/henge/internal/slackguard"
	"github.com/n-seiji/henge/internal/sqlguard"
)

type Access struct {
	Slack        SlackScope
	MCPServers   []string
	NoGitHub     bool
	Instructions string
	// MCP servers whose SQL may write; every other stdio server runs behind
	// the SQL guard.
	SQLWriters   []string
	guard        string
	openChannels string
}

// The channel a turn answers in. Slack MCP servers run behind henge's
// channel guard for it, or not at all.
type SlackScope struct {
	Channel string
	Name    string
	// Only the channel itself, not even public channels, for channels whose
	// members may not see the rest of the workspace.
	OwnOnly bool
}

func (access Access) slackGuardArgs() []string {
	args := []string{slackguard.Arg, "--channel", access.Slack.Channel}
	if access.Slack.Name != "" {
		args = append(args, "--name", access.Slack.Name)
	}
	if !access.Slack.OwnOnly && access.openChannels != "" {
		args = append(args, "--open-channels", access.openChannels)
	}
	return args
}

func (access Access) disabledServers(servers map[string]any) []string {
	off := make(map[string]bool)
	guarded := access.guard != "" && access.Slack.Channel != ""
	for _, name := range SlackServers(servers) {
		if !isStdio(servers[name]) || !guarded {
			off[name] = true
		}
	}
	if access.MCPServers != nil {
		for name := range servers {
			if !slices.Contains(access.MCPServers, name) {
				off[name] = true
			}
		}
	}
	return slices.Sorted(maps.Keys(off))
}

// The caller keeps --ignore-user-config and appends henge's security overrides
// after these, so local values cannot override them.
func loadConfigOverrides(path string, access Access) ([]string, error) {
	if path == "" {
		return nil, nil
	}
	var config map[string]any
	if _, err := toml.DecodeFile(path, &config); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("parse local Codex config %q: %w", path, err)
	}

	var overrides []string
	if err := flattenConfig(nil, config, &overrides); err != nil {
		return nil, fmt.Errorf("encode local Codex config %q: %w", path, err)
	}
	servers, _ := config["mcp_servers"].(map[string]any)
	overrides = guardServers(overrides, servers, access)
	overrides = disableServers(overrides, access.disabledServers(servers))
	sort.Strings(overrides)
	return overrides, nil
}

func LocalSlackServers(path string) (guarded, off []string, err error) {
	var config map[string]any
	if _, err := toml.DecodeFile(path, &config); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil, nil
		}
		return nil, nil, fmt.Errorf("parse local Codex config %q: %w", path, err)
	}
	servers, _ := config["mcp_servers"].(map[string]any)
	for _, name := range SlackServers(servers) {
		if isStdio(servers[name]) {
			guarded = append(guarded, name)
		} else {
			off = append(off, name)
		}
	}
	return guarded, off, nil
}

// Matching is broad rather than exact: a missed server would let a turn read
// every channel its token can.
func SlackServers(servers map[string]any) []string {
	var names []string
	for _, name := range slices.Sorted(maps.Keys(servers)) {
		server, _ := servers[name].(map[string]any)
		fields := []string{name}
		if url, ok := server["url"].(string); ok {
			fields = append(fields, url)
		}
		if command, ok := server["command"].(string); ok {
			fields = append(fields, command)
		}
		fields = append(fields, stringList(server["args"])...)
		for _, field := range fields {
			if strings.Contains(strings.ToLower(field), "slack") {
				names = append(names, name)
				break
			}
		}
	}
	return names
}

func isStdio(server any) bool {
	fields, _ := server.(map[string]any)
	_, ok := fields["command"].(string)
	return ok
}

func disableServers(overrides, names []string) []string {
	if len(names) == 0 {
		return overrides
	}
	enabledKeys := make(map[string]struct{}, len(names))
	for _, name := range names {
		enabledKeys[encodeDottedKey([]string{"mcp_servers", name, "enabled"})] = struct{}{}
	}
	kept := overrides[:0:0]
	for _, override := range overrides {
		key, _, _ := strings.Cut(override, "=")
		if _, ok := enabledKeys[key]; ok {
			continue
		}
		kept = append(kept, override)
	}
	for _, name := range names {
		kept = append(kept, encodeDottedKey([]string{"mcp_servers", name, "enabled"})+"=false")
	}
	return kept
}

// Every stdio server is wrapped, not only ones that look like databases: the
// guard passes through calls without SQL, and guessing by name would miss a
// renamed server. Servers reached by url cannot be wrapped.
func guardServers(overrides []string, servers map[string]any, access Access) []string {
	if access.guard == "" {
		return overrides
	}
	slack := SlackServers(servers)
	replaced := make(map[string]bool)
	var added []string
	for _, name := range slices.Sorted(maps.Keys(servers)) {
		server, _ := servers[name].(map[string]any)
		command, ok := server["command"].(string)
		if !ok {
			continue
		}
		args := stringList(server["args"])
		wrapped := false
		if !slices.Contains(access.SQLWriters, name) {
			command, args = access.guard, append([]string{sqlguard.Arg, "--", command}, args...)
			wrapped = true
		}
		if slices.Contains(slack, name) && access.Slack.Channel != "" {
			command, args = access.guard, append(append(access.slackGuardArgs(), "--", command), args...)
			wrapped = true
		}
		if !wrapped {
			continue
		}
		commandKey := encodeDottedKey([]string{"mcp_servers", name, "command"})
		argsKey := encodeDottedKey([]string{"mcp_servers", name, "args"})
		replaced[commandKey], replaced[argsKey] = true, true
		encodedArgs, _ := encodeTOMLValue(toAny(args))
		added = append(added, commandKey+"="+strconv.Quote(command), argsKey+"="+encodedArgs)
	}
	kept := overrides[:0:0]
	for _, override := range overrides {
		key, _, _ := strings.Cut(override, "=")
		if !replaced[key] {
			kept = append(kept, override)
		}
	}
	return append(kept, added...)
}

func toAny(values []string) []any {
	items := make([]any, len(values))
	for i, value := range values {
		items[i] = value
	}
	return items
}

func stringList(value any) []string {
	items, _ := value.([]any)
	list := make([]string, 0, len(items))
	for _, item := range items {
		if s, ok := item.(string); ok {
			list = append(list, s)
		}
	}
	return list
}

func flattenConfig(prefix []string, value map[string]any, overrides *[]string) error {
	if len(value) == 0 && len(prefix) > 0 {
		*overrides = append(*overrides, encodeDottedKey(prefix)+"={}")
		return nil
	}
	keys := make([]string, 0, len(value))
	for key := range value {
		if len(prefix) == 0 && isSecurityOwnedKey(key) {
			// Key name only: values may hold secrets.
			log.Printf("ignoring local Codex config key %q: security settings are owned by henge", key)
			continue
		}
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		path := append(append([]string(nil), prefix...), key)
		if nested, ok := value[key].(map[string]any); ok {
			if err := flattenConfig(path, nested, overrides); err != nil {
				return err
			}
			continue
		}
		encoded, err := encodeTOMLValue(value[key])
		if err != nil {
			return fmt.Errorf("%s: %w", strings.Join(path, "."), err)
		}
		*overrides = append(*overrides, encodeDottedKey(path)+"="+encoded)
	}
	return nil
}

func isSecurityOwnedKey(key string) bool {
	for _, prefix := range []string{
		"approval",
		"dangerously_",
		"default_permission",
		"developer_instruction",
		"permission",
		"profile",
		"sandbox",
		"shell_environment_policy",
	} {
		if strings.HasPrefix(key, prefix) {
			return true
		}
	}
	return false
}

func encodeDottedKey(path []string) string {
	encoded := make([]string, len(path))
	for i, key := range path {
		if isBareTOMLKey(key) {
			encoded[i] = key
		} else {
			encoded[i] = strconv.Quote(key)
		}
	}
	return strings.Join(encoded, ".")
}

func isBareTOMLKey(value string) bool {
	if value == "" {
		return false
	}
	for _, r := range value {
		if (r < 'a' || r > 'z') && (r < 'A' || r > 'Z') && (r < '0' || r > '9') && r != '_' && r != '-' {
			return false
		}
	}
	return true
}

func encodeTOMLValue(value any) (string, error) {
	switch value := value.(type) {
	case string:
		return strconv.Quote(value), nil
	case bool:
		return strconv.FormatBool(value), nil
	case int64:
		return strconv.FormatInt(value, 10), nil
	case float64:
		if math.IsNaN(value) {
			return "nan", nil
		}
		if math.IsInf(value, 1) {
			return "+inf", nil
		}
		if math.IsInf(value, -1) {
			return "-inf", nil
		}
		encoded := strconv.FormatFloat(value, 'g', -1, 64)
		if !strings.ContainsAny(encoded, ".eE") {
			encoded += ".0"
		}
		return encoded, nil
	case time.Time:
		switch value.Location().String() {
		case "datetime-local":
			return value.Format("2006-01-02T15:04:05.999999999"), nil
		case "date-local":
			return value.Format("2006-01-02"), nil
		case "time-local":
			return value.Format("15:04:05.999999999"), nil
		default:
			return value.Format(time.RFC3339Nano), nil
		}
	case []map[string]any:
		items := make([]string, len(value))
		for i, item := range value {
			encoded, err := encodeInlineTable(item)
			if err != nil {
				return "", err
			}
			items[i] = encoded
		}
		return "[" + strings.Join(items, ",") + "]", nil
	case []any:
		items := make([]string, len(value))
		for i, item := range value {
			encoded, err := encodeTOMLValue(item)
			if err != nil {
				return "", err
			}
			items[i] = encoded
		}
		return "[" + strings.Join(items, ",") + "]", nil
	case map[string]any:
		return encodeInlineTable(value)
	default:
		return "", fmt.Errorf("unsupported TOML value type %T", value)
	}
}

func encodeInlineTable(value map[string]any) (string, error) {
	items := make([]string, 0, len(value))
	for _, key := range slices.Sorted(maps.Keys(value)) {
		encoded, err := encodeTOMLValue(value[key])
		if err != nil {
			return "", err
		}
		items = append(items, encodeDottedKey([]string{key})+"="+encoded)
	}
	return "{" + strings.Join(items, ",") + "}", nil
}
