package shadow

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/redis/go-redis/v9"
)

// RedisStream is the reference durable sink: a Redis stream with a consumer
// group. Jobs are acknowledged after they ran; jobs of a worker that died
// are claimed by another after ClaimAfter.
type RedisStream struct {
	Client *redis.Client
	Stream string
	// MaxLen trims the stream approximately (default 100000).
	MaxLen int64
	// ClaimAfter is how long a delivered job may stay unacknowledged before
	// another worker takes it (default 2m).
	ClaimAfter time.Duration
}

// OpenRedisStream connects to url (redis:// or rediss://).
func OpenRedisStream(url, stream string) (*RedisStream, error) {
	opt, err := redis.ParseURL(url)
	if err != nil {
		return nil, err
	}
	return &RedisStream{Client: redis.NewClient(opt), Stream: stream}, nil
}

// Enqueue implements Sink.
func (s *RedisStream) Enqueue(ctx context.Context, job Job) error {
	data, err := json.Marshal(job)
	if err != nil {
		return err
	}
	max := s.MaxLen
	if max <= 0 {
		max = 100000
	}
	return s.Client.XAdd(ctx, &redis.XAddArgs{Stream: s.Stream, MaxLen: max, Approx: true, Values: map[string]any{"job": data}}).Err()
}

// Consume runs jobs with handle until ctx ends, workers at a time.
func (s *RedisStream) Consume(ctx context.Context, group, consumer string, workers int, handle func(context.Context, Job)) error {
	err := s.Client.XGroupCreateMkStream(ctx, s.Stream, group, "0").Err()
	if err != nil && !strings.Contains(err.Error(), "BUSYGROUP") {
		return err
	}
	if workers < 1 {
		workers = 1
	}
	claimAfter := s.ClaimAfter
	if claimAfter <= 0 {
		claimAfter = 2 * time.Minute
	}
	slots := make(chan struct{}, workers)
	run := func(msg redis.XMessage) {
		slots <- struct{}{}
		go func() {
			defer func() { <-slots }()
			var job Job
			if raw, ok := msg.Values["job"].(string); ok && json.Unmarshal([]byte(raw), &job) == nil {
				handle(ctx, job)
			}
			// Malformed messages are acknowledged too: retrying cannot fix them.
			_ = s.Client.XAck(context.WithoutCancel(ctx), s.Stream, group, msg.ID).Err()
		}()
	}
	lastClaim := time.Time{}
	for ctx.Err() == nil {
		if time.Since(lastClaim) > claimAfter/2 {
			lastClaim = time.Now()
			msgs, _, err := s.Client.XAutoClaim(ctx, &redis.XAutoClaimArgs{Stream: s.Stream, Group: group, Consumer: consumer, MinIdle: claimAfter, Start: "0", Count: int64(workers)}).Result()
			if err == nil {
				for _, m := range msgs {
					run(m)
				}
			}
		}
		res, err := s.Client.XReadGroup(ctx, &redis.XReadGroupArgs{Group: group, Consumer: consumer, Streams: []string{s.Stream, ">"}, Count: int64(workers), Block: 2 * time.Second}).Result()
		if errors.Is(err, redis.Nil) {
			continue
		}
		if err != nil {
			if ctx.Err() != nil {
				break
			}
			select {
			case <-ctx.Done():
			case <-time.After(time.Second):
			}
			continue
		}
		for _, st := range res {
			for _, m := range st.Messages {
				run(m)
			}
		}
	}
	// Wait for running jobs.
	for i := 0; i < workers; i++ {
		slots <- struct{}{}
	}
	return nil
}

// Close closes the client.
func (s *RedisStream) Close() error { return s.Client.Close() }
