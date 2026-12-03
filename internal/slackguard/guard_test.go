package slackguard

import (
	"bytes"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
)

func TestScopeAllowsOnlyOwnAndOpenChannels(t *testing.T) {
	scope := NewScope(Channel{ID: "C0OWN0001", Name: "own"}, []Channel{{ID: "C0PUB0001", Name: "general"}})
	tests := []struct {
		text string
		want bool
	}{
		{"in <#C0OWN0001|own> and <#C0PUB0001|general>", true},
		{"https://example.slack.com/archives/C0PRV0001/p100", false},
		{"from G0PRV0002", false},
		{"a DM D0DM00003", false},
		{"in:#general and #own", true},
		{"in:#secret-room", false},
		{"PR #123, color #ff0000, https://example.com/page#top", true},
		{"CHANGELOGS and DEADBEEFS", true},
	}
	for _, test := range tests {
		if got := scope.allowsText(test.text); got != test.want {
			t.Errorf("allowsText(%q) = %v, want %v", test.text, got, test.want)
		}
	}
}

func TestRunStopsCallsNamingOtherChannels(t *testing.T) {
	requests := strings.Join([]string{
		`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"read_channel","arguments":{"channel_id":"C0OWN0001"}}}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"read_channel","arguments":{"channel_id":"C0PRV0001"}}}`,
		`[{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"search","arguments":{"query":"in:#secret-room"}}}]`,
	}, "\n") + "\n"
	var out bytes.Buffer
	// cat stands in for the MCP server: whatever reaches it comes back.
	if err := Run([]string{"--channel", "C0OWN0001", "--", "cat"}, strings.NewReader(requests), &out, &bytes.Buffer{}); err != nil {
		t.Fatal(err)
	}
	got := out.String()
	if !strings.Contains(got, `"channel_id":"C0OWN0001"`) {
		t.Errorf("the call for the own channel did not reach the server:\n%s", got)
	}
	for _, unwanted := range []string{`"channel_id":"C0PRV0001"`, `"query":"in:#secret-room"`} {
		if strings.Contains(got, unwanted) {
			t.Errorf("refused call reached the server: %s\n%s", unwanted, got)
		}
	}
	if strings.Count(got, requestRefused) != 2 {
		t.Errorf("want two refusals:\n%s", got)
	}
}

func TestRunWithholdsResultsNamingOtherChannels(t *testing.T) {
	dir := t.TempDir()
	openFile := filepath.Join(dir, "open.json")
	if err := WriteOpenChannels(openFile, []Channel{{ID: "C0PUB0001", Name: "general"}}); err != nil {
		t.Fatal(err)
	}
	requests := strings.Join([]string{
		`{"jsonrpc":"2.0","id":0,"method":"tools/list"}`,
		`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"search","arguments":{"query":"invoice"}}}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"search","arguments":{"query":"invoice"}}}`,
	}, "\n") + "\n"
	responses := []string{
		`{"jsonrpc":"2.0","id":0,"result":{"tools":[{"name":"read_channel","description":"e.g. C0EXAMPLE1"}]}}`,
		`{"jsonrpc":"2.0","id":1,"result":{"content":[{"type":"text","text":"<#C0PUB0001|general> invoice sent"}]}}`,
		`{"jsonrpc":"2.0","id":2,"result":{"content":[{"type":"text","text":"<#C0PRV0001|secret-room> invoice overdue"}]}}`,
	}
	server := "read a; read b; read c; printf '%s\\n' " + shellQuote(responses...)
	var out bytes.Buffer
	if err := Run([]string{"--channel", "C0OWN0001", "--open-channels", openFile, "--", "sh", "-c", server}, strings.NewReader(requests), &out, &bytes.Buffer{}); err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != 3 || lines[0] != responses[0] || lines[1] != responses[1] {
		t.Fatalf("output =\n%s\nwant the tool list and the public result unchanged", out.String())
	}
	var withheld struct {
		ID     int `json:"id"`
		Result struct {
			IsError bool `json:"isError"`
		} `json:"result"`
	}
	if err := json.Unmarshal([]byte(lines[2]), &withheld); err != nil || withheld.ID != 2 || !withheld.Result.IsError || strings.Contains(lines[2], "overdue") {
		t.Fatalf("third line = %s, want a tool error for id 2 without the private content", lines[2])
	}
}

func shellQuote(values ...string) string {
	quoted := make([]string, len(values))
	for i, value := range values {
		quoted[i] = "'" + strings.ReplaceAll(value, "'", `'\''`) + "'"
	}
	return strings.Join(quoted, " ")
}
