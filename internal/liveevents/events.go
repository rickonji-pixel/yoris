// Package liveevents relays short-lived UI events between workers and API replicas.
// Durable task progress, approvals and final answers are always read from MySQL.
package liveevents

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	"e.coding.net/xverse-git/rickon-self/yoris/internal/harness"
	"github.com/redis/go-redis/v9"
)

type Store struct{ client *redis.Client }

func Open() (*Store, error) {
	url := os.Getenv("HARNESS_REDIS_URL")
	if url == "" {
		return nil, nil
	}
	o, err := redis.ParseURL(url)
	if err != nil {
		return nil, fmt.Errorf("invalid HARNESS_REDIS_URL")
	}
	o.MaxRetries = -1
	o.ContextTimeoutEnabled = true
	o.DialTimeout = 300 * time.Millisecond
	o.ReadTimeout = 300 * time.Millisecond
	o.WriteTimeout = 300 * time.Millisecond
	return &Store{client: redis.NewClient(o)}, nil
}
func (s *Store) Close() {
	if s != nil {
		s.client.Close()
	}
}
func key(task string) string { return "harness:live:" + task }

const stride int64 = 100000000

func (s *Store) Append(ctx context.Context, task string, epoch, position int64, e harness.Event) error {
	if e.MessageID != "" {
		e.MessageID = fmt.Sprintf("%d/%s", epoch, e.MessageID)
	}
	b, err := json.Marshal(e)
	if err != nil {
		return err
	}
	if position < 1 || position >= stride {
		return fmt.Errorf("invalid event position")
	}
	ctx, cancel := context.WithTimeout(ctx, 350*time.Millisecond)
	defer cancel()
	p := s.client.TxPipeline()
	k := key(task)
	p.XAdd(ctx, &redis.XAddArgs{Stream: k, ID: fmt.Sprintf("%d-%d", epoch, position), MaxLen: 10000, Approx: true, Values: map[string]interface{}{"data": string(b)}})
	p.Expire(ctx, k, time.Hour)
	_, err = p.Exec(ctx)
	return err
}
func (s *Store) Read(ctx context.Context, task string, after int64) ([]json.RawMessage, int64, bool, error) {
	out := []json.RawMessage{}
	if s == nil {
		return out, after, false, nil
	}
	ctx, cancel := context.WithTimeout(ctx, 350*time.Millisecond)
	defer cancel()
	rows, err := s.client.XRangeN(ctx, key(task), fmt.Sprintf("(%d-%d", after/stride, after%stride), "+", 51).Result()
	if err != nil {
		return out, after, false, err
	}
	more := len(rows) > 50
	if more {
		rows = rows[:50]
	}
	for _, m := range rows {
		a, b, ok := strings.Cut(m.ID, "-")
		if !ok {
			return nil, after, false, fmt.Errorf("invalid event cursor")
		}
		epoch, err := strconv.ParseInt(a, 10, 64)
		if err != nil {
			return nil, after, false, err
		}
		n, err := strconv.ParseInt(b, 10, 64)
		if err != nil {
			return nil, after, false, err
		}
		raw, ok := m.Values["data"].(string)
		if !ok || !json.Valid([]byte(raw)) {
			return nil, after, false, fmt.Errorf("invalid event data")
		}
		out = append(out, json.RawMessage(raw))
		after = epoch*stride + n
	}
	return out, after, more, nil
}
