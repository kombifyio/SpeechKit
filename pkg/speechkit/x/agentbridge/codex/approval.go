package codex

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/kombifyio/SpeechKit/pkg/speechkit/x/agentbridge"
)

// maxApprovalDiffBytes caps the diff text one patch approval carries to the
// host card. A longer patch is cut, and the card says so.
const maxApprovalDiffBytes = 256 << 10

// maxTrackedItems bounds the item cache approvals are resolved against.
const maxTrackedItems = 256

// approvalParams is the union of the approval request shapes: v2
// item/commandExecution|fileChange/requestApproval (threadId, turnId,
// itemId, reason, optional command string and cwd, grantRoot) and v1
// execCommandApproval (conversationId, callId, command as an argv, cwd,
// reason) / applyPatchApproval (fileChanges keyed by path, grantRoot).
type approvalParams struct {
	ThreadID       string                     `json:"threadId"`
	ConversationID string                     `json:"conversationId"`
	TurnID         string                     `json:"turnId"`
	ItemID         string                     `json:"itemId"`
	Command        json.RawMessage            `json:"command"`
	Cwd            string                     `json:"cwd"`
	Reason         string                     `json:"reason"`
	FileChanges    map[string]json.RawMessage `json:"fileChanges"`
	GrantRoot      string                     `json:"grantRoot"`
}

// trackedItem is what item notifications told us about a command or file
// change before its approval request arrived: v2 approval requests may
// carry only the item id.
type trackedItem struct {
	command string
	cwd     string
	files   []agentbridge.FileChange
}

// isV1Approval reports the legacy request methods, which answer with the
// ReviewDecision vocabulary instead of accept/decline.
func isV1Approval(method string) bool {
	return method == reqExecApprovalV1 || method == reqApplyPatchV1
}

// wireDecision maps a bridge decision to the method's response vocabulary.
func wireDecision(method string, d agentbridge.Decision) string {
	approve := d == agentbridge.DecisionApprove
	switch {
	case isV1Approval(method) && approve:
		return wireDecisionApprovedV1
	case isV1Approval(method):
		return wireDecisionDeniedV1
	case approve:
		return wireDecisionAccept
	default:
		return wireDecisionDecline
	}
}

// newApprovalID returns an unguessable id that is unique across calls and
// app-server sessions, so a stale card or a guessed id never answers a
// later request.
func newApprovalID() (string, error) {
	var buf [16]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return "", err
	}
	return "approval-" + hex.EncodeToString(buf[:]), nil
}

// decodeApproval turns a request into what the host shows. It fails when
// the side effect cannot be shown — a command approval without a command, a
// patch approval without files or a grant root — because the user must
// never decide on the agent's stated reason alone.
func decodeApproval(kind string, params json.RawMessage, tracked trackedItem) (*agentbridge.ApprovalRequest, approvalParams, error) {
	var p approvalParams
	if err := json.Unmarshal(params, &p); err != nil {
		return nil, p, fmt.Errorf("decode approval params: %w", err)
	}
	if p.ThreadID == "" {
		p.ThreadID = p.ConversationID
	}
	req := &agentbridge.ApprovalRequest{Kind: kind, Summary: p.Reason, Cwd: p.Cwd, GrantRoot: p.GrantRoot}
	switch kind {
	case "command":
		command, err := decodeCommand(p.Command)
		if err != nil {
			return nil, p, err
		}
		if strings.TrimSpace(command) == "" {
			command = tracked.command
		}
		if req.Cwd == "" {
			// tracked is the item this request names, so its cwd is the
			// request's own.
			req.Cwd = tracked.cwd
		}
		if strings.TrimSpace(command) == "" {
			return nil, p, errors.New("command approval carries no command")
		}
		req.Command = command
	case "patch":
		files, err := decodeFileChanges(p.FileChanges)
		if err != nil {
			return nil, p, err
		}
		if len(files) == 0 {
			files = tracked.files
		}
		if len(files) == 0 && strings.TrimSpace(req.GrantRoot) == "" {
			return nil, p, errors.New("patch approval carries no file changes")
		}
		req.Files = capDiffs(files)
	default:
		// Permissions and anything newer: show the request as delivered,
		// minus bookkeeping ids and the model-written reason.
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(params, &fields); err != nil {
			return nil, p, fmt.Errorf("decode approval params: %w", err)
		}
		for _, key := range []string{"threadId", "conversationId", "turnId", "itemId", "callId", "reason"} {
			delete(fields, key)
		}
		if len(fields) == 0 {
			return nil, p, errors.New("approval request carries nothing to show")
		}
		shown, err := json.MarshalIndent(fields, "", "  ")
		if err != nil {
			return nil, p, err
		}
		req.Command = string(shown)
	}
	return req, p, nil
}

// decodeCommand accepts the command as a string (v2) or an argv (v1). An
// argv is joined with POSIX shell quoting so every argument boundary stays
// visible.
func decodeCommand(raw json.RawMessage) (string, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return "", nil
	}
	var command string
	if err := json.Unmarshal(trimmed, &command); err == nil {
		return command, nil
	}
	var argv []string
	if err := json.Unmarshal(trimmed, &argv); err != nil {
		return "", fmt.Errorf("approval command is neither a string nor an argv: %w", err)
	}
	return joinArgv(argv), nil
}

func commandFromAny(value any) string {
	switch v := value.(type) {
	case string:
		return v
	case []any:
		argv := make([]string, 0, len(v))
		for _, part := range v {
			s, ok := part.(string)
			if !ok {
				return ""
			}
			argv = append(argv, s)
		}
		return joinArgv(argv)
	default:
		return ""
	}
}

func joinArgv(argv []string) string {
	quoted := make([]string, len(argv))
	for i, arg := range argv {
		quoted[i] = shellQuote(arg)
	}
	return strings.Join(quoted, " ")
}

// shellQuote leaves plain words alone and single-quotes everything else.
func shellQuote(arg string) string {
	if arg == "" {
		return "''"
	}
	for _, r := range arg {
		plain := r < utf8.RuneSelf && (r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || strings.ContainsRune("_@%+=:,./-", r))
		if !plain {
			return "'" + strings.ReplaceAll(arg, "'", `'\''`) + "'"
		}
	}
	return arg
}

// decodeFileChanges reads v1 fileChanges (path -> change). Any entry that
// cannot be read fails the whole request: a card must not leave a file out.
func decodeFileChanges(raw map[string]json.RawMessage) ([]agentbridge.FileChange, error) {
	files := make([]agentbridge.FileChange, 0, len(raw))
	for path, body := range raw {
		var value map[string]any
		if err := json.Unmarshal(body, &value); err != nil {
			return nil, fmt.Errorf("decode file change %q: %w", path, err)
		}
		change, ok := fileChangeFromMap(path, value)
		if !ok {
			return nil, fmt.Errorf("file change %q has an unknown shape", path)
		}
		files = append(files, change)
	}
	sort.Slice(files, func(i, j int) bool { return files[i].Path < files[j].Path })
	return files, nil
}

// fileChangeFromMap reads one change in any of the shapes Codex uses:
// {"type":"update","unified_diff":…,"move_path":…}, the externally tagged
// {"update":{…}}, and the v2 item form {"path":…,"kind":…,"diff":…}.
func fileChangeFromMap(path string, value map[string]any) (agentbridge.FileChange, bool) {
	if p := stringField(value, "path"); p != "" {
		path = p
	}
	kind := stringField(value, "type")
	body := value
	if kind == "" {
		switch k := value["kind"].(type) {
		case string:
			kind = k
		case map[string]any:
			kind = stringField(k, "type")
			if move := firstString(k, "move_path", "movePath"); move != "" {
				kind += " → " + move
			}
		}
	}
	if kind == "" {
		for _, candidate := range []string{"add", "delete", "update"} {
			if sub, ok := value[candidate].(map[string]any); ok {
				kind, body = candidate, sub
				break
			}
		}
	}
	if move := firstString(body, "move_path", "movePath"); move != "" {
		kind += " → " + move
	}
	diff := firstString(body, "unified_diff", "unifiedDiff", "diff", "content")
	if path == "" || (kind == "" && diff == "") {
		return agentbridge.FileChange{}, false
	}
	return agentbridge.FileChange{Path: path, Kind: kind, Diff: diff}, true
}

func firstString(m map[string]any, keys ...string) string {
	for _, key := range keys {
		if s := stringField(m, key); s != "" {
			return s
		}
	}
	return ""
}

// capDiffs bounds the diff text a card carries; a cut diff says so.
func capDiffs(files []agentbridge.FileChange) []agentbridge.FileChange {
	out := make([]agentbridge.FileChange, len(files))
	budget := maxApprovalDiffBytes
	for i, file := range files {
		if len(file.Diff) > budget {
			cut := strings.ToValidUTF8(file.Diff[:budget], "")
			file.Diff = fmt.Sprintf("%s\n… [diff cut here: %d more bytes are not shown]", cut, len(file.Diff)-len(cut))
		}
		budget -= min(budget, len(file.Diff))
		out[i] = file
	}
	return out
}

// trackFromItem extracts what an approval may later need from an item
// notification (v2 camelCase or snake_case item types).
func trackFromItem(item map[string]any) (string, trackedItem, bool) {
	id := stringField(item, "id")
	if id == "" {
		return "", trackedItem{}, false
	}
	kind := stringField(item, "type")
	if kind == "" {
		kind = stringField(item, "item_type")
	}
	switch kind {
	case "commandExecution", "command_execution":
		return id, trackedItem{command: commandFromAny(item["command"]), cwd: stringField(item, "cwd")}, true
	case "fileChange", "file_change":
		changes, _ := item["changes"].([]any)
		files := make([]agentbridge.FileChange, 0, len(changes))
		for _, raw := range changes {
			value, ok := raw.(map[string]any)
			if !ok {
				return "", trackedItem{}, false
			}
			change, ok := fileChangeFromMap("", value)
			if !ok {
				return "", trackedItem{}, false
			}
			files = append(files, change)
		}
		return id, trackedItem{files: files}, true
	default:
		return "", trackedItem{}, false
	}
}
