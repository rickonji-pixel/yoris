package taskdb

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"e.coding.net/xverse-git/rickon-self/yoris/internal/sessionarchive"
	"e.coding.net/xverse-git/rickon-self/yoris/internal/taskstate"
)

const contentReferencePrefix = "sha256:"

// User inputs must be available to a worker on another machine before admission.
func (d *DB) storeGoal(ctx context.Context, text string) (string, error) {
	if !d.mysql {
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
	return contentReferencePrefix + h, nil
}
func (d *DB) resolveGoal(ctx context.Context, ref string) (string, error) {
	if !d.mysql {
		return ref, nil
	}
	hash, ok := strings.CutPrefix(ref, contentReferencePrefix)
	if !ok || !taskstate.ObjectID.MatchString(hash) {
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

// Accepted inputs and approval objects are synchronously published in cloud mode.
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
		Text       string
		ContentRef string `json:"content_ref"`
	}
	if err := json.Unmarshal(payload, &p); err != nil {
		return "", err
	}
	if !d.mysql {
		return p.Text, nil
	}
	return d.resolveGoal(ctx, p.ContentRef)
}

// Approval/recovery descriptions may include complete file contents in arguments.
// Persist only the payload hash and the call ID used by SQL decision predicates.
func (d *DB) storedControlPayload(c Control) (string, error) {
	if !d.mysql || c.Kind == "cancel" || c.Kind == "steer" {
		return string(c.Payload), nil
	}
	h, err := d.content.PutContent(context.Background(), c.Payload)
	if err != nil {
		return "", err
	}
	if files, ok := d.content.(*sessionarchive.Files); !ok || files.Store != nil {
		if err = d.content.ArchiveContents(context.Background(), []string{h}); err != nil {
			return "", err
		}
	}
	var meta struct {
		CallID string `json:"call_id"`
	}
	if err = json.Unmarshal(c.Payload, &meta); err != nil {
		return "", err
	}
	b, err := json.Marshal(struct {
		Hash   string `json:"payload_sha"`
		CallID string `json:"call_id"`
	}{h, meta.CallID})
	return string(b), err
}
func (d *DB) resolvedControlPayload(c Control, payload string) (json.RawMessage, error) {
	if !d.mysql || c.Kind == "cancel" || c.Kind == "steer" {
		return json.RawMessage(payload), nil
	}
	var ref struct {
		Hash string `json:"payload_sha"`
	}
	if err := json.Unmarshal([]byte(payload), &ref); err != nil {
		return nil, err
	}
	if !taskstate.ObjectID.MatchString(ref.Hash) {
		return nil, fmt.Errorf("control payload reference is missing")
	}
	return d.inputBytes(context.Background(), ref.Hash)
}
