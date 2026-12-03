package slackguard

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
)

const Arg = "mcp-slack-guard"

const maxMessageBytes = 64 << 20

type Channel struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

type openChannelsFile struct {
	Channels []Channel `json:"channels"`
}

func WriteOpenChannels(path string, channels []Channel) error {
	data, err := json.Marshal(openChannelsFile{Channels: channels})
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	// Renamed into place: a guard starting mid-write would otherwise read a
	// cut list and refuse channels that are open.
	tmp, err := os.CreateTemp(filepath.Dir(path), ".open-channels-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}

func readOpenChannels(path string) ([]Channel, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var file openChannelsFile
	if err := json.Unmarshal(data, &file); err != nil {
		return nil, err
	}
	return file.Channels, nil
}

type Scope struct {
	ids   map[string]bool
	names map[string]bool
}

func NewScope(own Channel, open []Channel) Scope {
	scope := Scope{ids: make(map[string]bool), names: make(map[string]bool)}
	for _, channel := range append([]Channel{own}, open...) {
		if channel.ID != "" {
			scope.ids[channel.ID] = true
		}
		if channel.Name != "" {
			scope.names[strings.ToLower(channel.Name)] = true
		}
	}
	return scope
}

var (
	channelID = regexp.MustCompile(`\b[CGD][A-Z0-9]{8,}\b`)
	// A # right after a word, path or another # belongs to a URL fragment
	// or an anchor, not to a channel.
	channelName = regexp.MustCompile(`(?:^|[^\p{L}\p{N}_/&.#=-])#([\p{L}\p{N}_-]+)`)
	// IDs in <#C...|name> are checked as IDs; digits are issue numbers and
	// hex runs are colors.
	notChannel = regexp.MustCompile(`^(?:[CGD][A-Z0-9]{8,}|[0-9]+|[0-9a-fA-F]{3}|[0-9a-fA-F]{6}|[0-9a-fA-F]{8})$`)
)

// An allowlist rather than a list of closed channels: the Slack MCP's token
// may read private channels and DMs that henge's bot cannot even see.
func (s Scope) allowsText(text string) bool {
	for _, id := range channelID.FindAllString(text, -1) {
		if strings.ContainsAny(id, "0123456789") && !s.ids[id] {
			return false
		}
	}
	for _, match := range channelName.FindAllStringSubmatch(text, -1) {
		if !notChannel.MatchString(match[1]) && !s.names[strings.ToLower(match[1])] {
			return false
		}
	}
	return true
}

func (s Scope) allows(raw json.RawMessage) bool {
	if len(raw) == 0 {
		return true
	}
	var value any
	if err := json.Unmarshal(raw, &value); err != nil {
		return false
	}
	return s.allowsValue(value)
}

func (s Scope) allowsValue(value any) bool {
	switch value := value.(type) {
	case string:
		return s.allowsText(value)
	case []any:
		for _, item := range value {
			if !s.allowsValue(item) {
				return false
			}
		}
	case map[string]any:
		for key, item := range value {
			if !s.allowsText(key) || !s.allowsValue(item) {
				return false
			}
		}
	}
	return true
}

type message struct {
	JSONRPC string          `json:"jsonrpc,omitempty"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Params  json.RawMessage `json:"params,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   json.RawMessage `json:"error,omitempty"`
}

// Only these carry Slack content back; tools/list and the like may quote
// example IDs in their descriptions.
var contentMethods = map[string]bool{"tools/call": true, "resources/read": true, "prompts/get": true}

type guard struct {
	scope   Scope
	mu      sync.Mutex
	pending map[string]string
}

func Run(args []string, stdin io.Reader, stdout, stderr io.Writer) error {
	flags := flag.NewFlagSet(Arg, flag.ContinueOnError)
	flags.SetOutput(stderr)
	var own Channel
	flags.StringVar(&own.ID, "channel", "", "")
	flags.StringVar(&own.Name, "name", "", "")
	openFile := flags.String("open-channels", "", "")
	if err := flags.Parse(args); err != nil {
		return err
	}
	command := flags.Args()
	if len(command) == 0 {
		return fmt.Errorf("%s: no MCP server command", Arg)
	}
	var open []Channel
	if *openFile != "" {
		var err error
		// Without the list only the turn's own channel stays readable.
		if open, err = readOpenChannels(*openFile); err != nil {
			fmt.Fprintf(stderr, "%s: read open channels: %v\n", Arg, err)
		}
	}
	g := &guard{scope: NewScope(own, open), pending: make(map[string]string)}

	cmd := exec.Command(command[0], command[1:]...)
	cmd.Stderr = stderr
	serverIn, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	serverOut, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	out := &lockedWriter{w: stdout}
	go func() {
		g.relayRequests(stdin, serverIn, out)
		serverIn.Close()
	}()
	g.relayResponses(serverOut, out)
	return cmd.Wait()
}

func (g *guard) relayRequests(client io.Reader, server io.Writer, reply *lockedWriter) {
	scanner := bufio.NewScanner(client)
	scanner.Buffer(make([]byte, 0, 64<<10), maxMessageBytes)
	for scanner.Scan() {
		line := scanner.Bytes()
		items, batch, ok := parse(line)
		if !ok {
			server.Write(append(bytes.Clone(line), '\n'))
			continue
		}
		blocked := false
		for _, item := range items {
			if !g.scope.allows(item.Params) {
				blocked = true
			}
		}
		if blocked {
			// One refused call drops the whole batch, so the server never
			// runs part of what was sent together.
			var refusals []json.RawMessage
			for _, item := range items {
				if len(item.ID) > 0 {
					refusals = append(refusals, refusal(item.ID, item.Method, requestRefused))
				}
			}
			if len(refusals) > 0 {
				reply.Write(append(encode(refusals, batch), '\n'))
			}
			continue
		}
		g.mu.Lock()
		for _, item := range items {
			if len(item.ID) > 0 && contentMethods[item.Method] {
				g.pending[string(item.ID)] = item.Method
			}
		}
		g.mu.Unlock()
		if _, err := server.Write(append(bytes.Clone(line), '\n')); err != nil {
			return
		}
	}
}

func (g *guard) relayResponses(from io.Reader, to *lockedWriter) {
	reader := bufio.NewReaderSize(from, 64<<10)
	for {
		line, err := reader.ReadBytes('\n')
		if out := g.filterResponse(line); out != nil {
			if _, werr := to.Write(append(out, '\n')); werr != nil {
				io.Copy(io.Discard, reader)
				return
			}
		}
		if err != nil {
			return
		}
	}
}

func (g *guard) filterResponse(line []byte) []byte {
	if len(bytes.TrimSpace(line)) == 0 {
		return nil
	}
	items, batch, ok := parse(line)
	if !ok {
		// Not JSON-RPC, so it cannot be checked; Codex would discard it anyway.
		return nil
	}
	kept := make([]json.RawMessage, 0, len(items))
	changed := false
	for _, item := range items {
		raw, _ := json.Marshal(item)
		if item.Method != "" {
			if !g.scope.allows(item.Params) {
				changed = true
				continue
			}
			kept = append(kept, raw)
			continue
		}
		g.mu.Lock()
		method, tracked := g.pending[string(item.ID)]
		delete(g.pending, string(item.ID))
		g.mu.Unlock()
		if tracked && !(g.scope.allows(item.Result) && g.scope.allows(item.Error)) {
			kept = append(kept, refusal(item.ID, method, resultWithheld))
			changed = true
			continue
		}
		kept = append(kept, raw)
	}
	if !changed {
		return bytes.TrimRight(line, "\r\n")
	}
	if len(kept) == 0 {
		return nil
	}
	return encode(kept, batch)
}

func parse(line []byte) ([]message, bool, bool) {
	trimmed := bytes.TrimSpace(line)
	if len(trimmed) > 0 && trimmed[0] == '[' {
		var items []message
		if err := json.Unmarshal(trimmed, &items); err != nil {
			return nil, true, false
		}
		return items, true, true
	}
	var item message
	if err := json.Unmarshal(trimmed, &item); err != nil {
		return nil, false, false
	}
	return []message{item}, false, true
}

func encode(items []json.RawMessage, batch bool) []byte {
	if batch {
		data, _ := json.Marshal(items)
		return data
	}
	return items[0]
}

const (
	requestRefused = "henge stopped this Slack call"
	resultWithheld = "henge withheld this Slack result"
	refusalReason  = ": it names a channel that work in this channel may not read (a private channel, a Slack Connect channel, a DM, or a channel henge does not know as public). Narrow the lookup to this channel or to public channels, for example with in:#channel-name. Do not try to reach that content another way; tell the requester it can only be read from its own channel."
)

func refusal(id json.RawMessage, method, prefix string) json.RawMessage {
	text := prefix + refusalReason
	var body map[string]any
	if method == "tools/call" {
		body = map[string]any{"jsonrpc": "2.0", "id": id, "result": map[string]any{
			"isError": true,
			"content": []map[string]string{{"type": "text", "text": text}},
		}}
	} else {
		body = map[string]any{"jsonrpc": "2.0", "id": id, "error": map[string]any{"code": -32600, "message": text}}
	}
	data, _ := json.Marshal(body)
	return data
}

type lockedWriter struct {
	mu sync.Mutex
	w  io.Writer
}

func (l *lockedWriter) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.w.Write(p)
}

func Main(args []string) {
	if err := Run(args, os.Stdin, os.Stdout, os.Stderr); err != nil {
		if exit, ok := errors.AsType[*exec.ExitError](err); ok {
			os.Exit(exit.ExitCode())
		}
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
