package taskdb

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"unicode/utf8"

	"e.coding.net/xverse-git/rickon-self/yoris/internal/sessionarchive"
	"e.coding.net/xverse-git/rickon-self/yoris/internal/taskstate"
)

// InlineBodyLimit is the threshold above which user inputs, final answers,
// call arguments, or synthetic messages spill to objects/<sha[:2]>/<sha>.
const InlineBodyLimit = 32 * 1024

// ApprovalPreviewLimit bounds the serialized arguments preview stored in
// control_requests for human approval popups. Exact execution verification
// relies on the 64-char binding SHA-256 column, never on the preview text.
const (
	approvalFieldPreviewBytes = 512
	approvalArgsPreviewBytes  = 1024
)

const spilledObjectPrefix = "\x00sha256:"

// storeGoal keeps ordinary user inputs inline in MySQL (zero file/COS IO).
// Only oversized inputs (> 32 KiB) spill to objects/<sha[:2]>/<sha> and sync
// to COS so any worker can claim the task.
func (d *DB) storeGoal(ctx context.Context, text string) (string, error) {
	if !d.mysql || (len(text) <= InlineBodyLimit && !strings.HasPrefix(text, spilledObjectPrefix)) {
		return text, nil
	}
	b, err := json.Marshal(taskstate.Message{Role: "user", Content: &text})
	if err != nil {
		return "", err
	}
	if d.content == nil {
		return "", fmt.Errorf("context file store is not configured")
	}
	h, err := d.content.PutContent(ctx, b)
	if err != nil {
		return "", err
	}
	// Single-machine MySQL deployments share this persistent directory.
	if files, ok := d.content.(*sessionarchive.Files); !ok || files.Store != nil {
		if err = d.content.ArchiveContents(ctx, []string{h}); err != nil {
			return "", err
		}
	}
	return spilledObjectPrefix + h, nil
}

func (d *DB) resolveGoal(ctx context.Context, stored string) (string, error) {
	if !d.mysql {
		return stored, nil
	}
	hash, spilled := strings.CutPrefix(stored, spilledObjectPrefix)
	if !spilled {
		return stored, nil
	}
	if !taskstate.ObjectID.MatchString(hash) {
		return "", fmt.Errorf("%w: invalid task input reference", sessionarchive.ErrContentCorrupt)
	}
	b, err := d.inputBytes(ctx, hash)
	if err != nil {
		return "", err
	}
	var m taskstate.Message
	if err = json.Unmarshal(b, &m); err != nil {
		return "", fmt.Errorf("%w: invalid goal body", sessionarchive.ErrContentCorrupt)
	}
	if m.Role != "user" || m.Content == nil {
		return "", fmt.Errorf("%w: invalid task input object", sessionarchive.ErrContentCorrupt)
	}
	return *m.Content, nil
}

// Accepted oversized inputs are synchronously published in cloud mode.
// A missing published input must never enter the ordinary unarchived-tail fallback.
func (d *DB) inputBytes(ctx context.Context, hash string) ([]byte, error) {
	b, err := d.content.GetContent(ctx, hash)
	if files, ok := d.content.(*sessionarchive.Files); !ok || files.Store != nil {
		err = publishedError(hash, err)
	}
	return b, err
}

func (d *DB) submissionDigest(goal string) string {
	if d.mysql {
		return taskstate.Hash([]byte(goal))
	}
	return goal
}

func (d *DB) steeringText(ctx context.Context, payload []byte) (string, error) {
	var p struct {
		Text       string `json:"text"`
		ContentRef string `json:"content_ref"`
	}
	if err := json.Unmarshal(payload, &p); err != nil {
		return "", err
	}
	if p.ContentRef != "" {
		return d.resolveGoal(ctx, p.ContentRef)
	}
	return p.Text, nil
}

// storedControlPayload keeps control_requests 100% in MySQL (never touches
// local files or COS). Human approval payloads store a bounded display preview
// (~1-2 KiB max); tamper-proof execution verification uses control_requests.binding.
func (d *DB) storedControlPayload(c Control) (string, error) {
	if !d.mysql || c.Kind == "cancel" || c.Kind == "steer" {
		return string(c.Payload), nil
	}
	return compactApprovalPayload(c.Payload)
}

func (d *DB) resolvedControlPayload(_ Control, payload string) (json.RawMessage, error) {
	return json.RawMessage(payload), nil
}

func truncateUTF8(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	n := maxBytes
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return fmt.Sprintf("%s... (truncated, %d bytes total)", s[:n], len(s))
}

func compactApprovalPayload(raw []byte) (string, error) {
	if len(raw) == 0 {
		return "{}", nil
	}
	var obj map[string]any
	if err := json.Unmarshal(raw, &obj); err != nil {
		return "", err
	}
	if args, ok := obj["arguments"]; ok && args != nil {
		argsBytes, _ := json.Marshal(args)
		if len(argsBytes) > approvalArgsPreviewBytes {
			if m, ok := args.(map[string]any); ok {
				preview := make(map[string]any, len(m))
				for k, v := range m {
					switch s := v.(type) {
					case string:
						preview[k] = truncateUTF8(s, approvalFieldPreviewBytes)
					default:
						vb, _ := json.Marshal(v)
						if len(vb) > approvalFieldPreviewBytes {
							preview[k] = truncateUTF8(string(vb), approvalFieldPreviewBytes)
						} else {
							preview[k] = v
						}
					}
				}
				pb, _ := json.Marshal(preview)
				if len(pb) <= approvalArgsPreviewBytes*2 {
					obj["arguments"] = preview
				} else {
					obj["arguments"] = map[string]any{
						"preview":     truncateUTF8(string(argsBytes), approvalArgsPreviewBytes),
						"total_bytes": len(argsBytes),
					}
				}
			} else {
				obj["arguments"] = map[string]any{
					"preview":     truncateUTF8(string(argsBytes), approvalArgsPreviewBytes),
					"total_bytes": len(argsBytes),
				}
			}
		}
	}
	b, err := json.Marshal(obj)
	return string(b), err
}
