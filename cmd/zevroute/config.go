package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/url"
	"os"
	"sync/atomic"
	"time"

	clientv3 "go.etcd.io/etcd/client/v3"
)

const configKey = "/zevroute/v1/config"

type target struct {
	URL string `json:"url"`
	Model string `json:"model"`
	TokenEnv string `json:"token_env,omitempty"`
}

type candidate struct {
	Target string `json:"target"`
	Weight int `json:"weight"`
}

type tier struct {
	TimeoutMS int `json:"timeout_ms"`
	ReserveMS int `json:"reserve_ms,omitempty"`
	Candidates []candidate `json:"candidates"`
}

type scene struct {
	BudgetMS int `json:"budget_ms"`
	MaxAttempts int `json:"max_attempts"`
	AllowReplay bool `json:"allow_replay,omitempty"`
	Tiers []tier `json:"tiers"`
}

type config struct {
	Targets map[string]target `json:"targets"`
	Scenes map[string]scene `json:"scenes"`
}

type snapshot struct {
	config
	revision int64
}

func decodeConfig(data []byte) (config, error) {
	var cfg config
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&cfg); err != nil {
		return cfg, err
	}
	if decoder.Decode(new(any)) != io.EOF {
		return cfg, fmt.Errorf("expected one configuration document")
	}
	if len(cfg.Scenes) == 0 || len(cfg.Targets) == 0 {
		return cfg, fmt.Errorf("scenes and targets are required")
	}
	for name, t := range cfg.Targets {
		u, err := url.Parse(t.URL)
		if err != nil || u.Hostname() == "" || (u.Scheme != "https" && u.Scheme != "http") || u.User != nil || u.Fragment != "" || t.Model == "" || name == "" {
			return cfg, fmt.Errorf("invalid target %q", name)
		}
	}
	for name, s := range cfg.Scenes {
		if name == "" || s.BudgetMS < 1 || s.BudgetMS > 600000 || s.MaxAttempts < 1 || s.MaxAttempts > 8 || len(s.Tiers) == 0 || len(s.Tiers) > 8 {
			return cfg, fmt.Errorf("invalid limits for scene %q", name)
		}
		seen := make(map[string]bool)
		for index, t := range s.Tiers {
			if t.ReserveMS < 0 || t.ReserveMS >= s.BudgetMS || t.TimeoutMS < 1 || t.TimeoutMS > s.BudgetMS || len(t.Candidates) == 0 || len(t.Candidates) > 32 || (index == len(s.Tiers)-1 && t.ReserveMS != 0) {
				return cfg, fmt.Errorf("invalid tier in scene %q", name)
			}
			for _, c := range t.Candidates {
				if _, ok := cfg.Targets[c.Target]; !ok || seen[c.Target] || c.Weight < 1 || c.Weight > 10000 {
					return cfg, fmt.Errorf("invalid or repeated candidate %q in scene %q", c.Target, name)
				}
				seen[c.Target] = true
			}
		}
	}
	return cfg, nil
}

func fileSnapshot(path string) (*snapshot, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	cfg, err := decodeConfig(data)
	return &snapshot{config: cfg}, err
}

func syncConfig(ctx context.Context, client *clientv3.Client, current *atomic.Pointer[snapshot]) {
	for ctx.Err() == nil {
		readCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		response, err := client.Get(readCtx, configKey)
		cancel()
		if err == nil {
			if len(response.Kvs) > 0 {
				entry := response.Kvs[0]
				activate(current, entry.Value, entry.ModRevision)
			}
			watchCtx, stop := context.WithTimeout(ctx, 30*time.Second)
			for batch := range client.Watch(watchCtx, configKey, clientv3.WithRev(response.Header.Revision+1)) {
				if batch.Err() != nil {
					break
				}
				for _, event := range batch.Events {
					if event.Type == clientv3.EventTypePut {
						activate(current, event.Kv.Value, event.Kv.ModRevision)
					}
				}
			}
			stop()
		} else if ctx.Err() == nil {
			log.Print("etcd config read failed")
		}
		select {
		case <-ctx.Done():
		case <-time.After(time.Second):
		}
	}
}

func activate(current *atomic.Pointer[snapshot], data []byte, revision int64) {
	if existing := current.Load(); existing != nil && existing.revision >= revision {
		return
	}
	cfg, err := decodeConfig(data)
	if err != nil {
		log.Printf("rejected gateway configuration at revision %d", revision)
		return
	}
	current.Store(&snapshot{config: cfg, revision: revision})
	log.Printf("activated configuration revision %d", revision)
}

func publish(ctx context.Context, client *clientv3.Client, path string, expected int64) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	if len(data) > 512*1024 {
		return fmt.Errorf("configuration exceeds 512 KiB")
	}
	if _, err := decodeConfig(data); err != nil {
		return err
	}
	result, err := client.Txn(ctx).
		If(clientv3.Compare(clientv3.ModRevision(configKey), "=", expected)).
		Then(clientv3.OpPut(configKey, string(data))).Commit()
	if err != nil {
		return err
	}
	if !result.Succeeded {
		return fmt.Errorf("configuration revision changed, inspect etcd before publishing")
	}
	fmt.Println(result.Header.Revision)
	return nil
}
