package ops

import "github.com/ZevZev-AI/zevroute/internal/config"

func target(name, provider string) *config.CTarget {
	return &config.CTarget{Name: name, Provider: &config.CProvider{Name: provider}}
}
