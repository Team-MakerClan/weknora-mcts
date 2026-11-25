package main

import (
	"context"

	"github.com/Tencent/WeKnora/internal/config"
	"github.com/Tencent/WeKnora/internal/logger"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	"go.uber.org/dig"
)

// runDeciderBoot starts the MCTS coarse gate before the HTTP server is built.
//
// A required sidecar is booted synchronously so a failure aborts startup; an
// optional one boots in the background and never delays or blocks serving.
func runDeciderBoot(c *dig.Container) {
	err := c.Invoke(func(cfg *config.Config, decider interfaces.KnowledgeDecider) error {
		required := cfg != nil && cfg.Decider != nil && cfg.Decider.IsEnabled() && cfg.Decider.Required
		blocking := required || (cfg != nil && cfg.Decider != nil && cfg.Decider.BootBlocking)
		if blocking {
			return decider.Boot(context.Background())
		}
		go func() {
			if bootErr := decider.Boot(context.Background()); bootErr != nil {
				logger.Errorf(context.Background(), "[decider] gate boot failed: %v", bootErr)
			}
		}()
		return nil
	})
	if err != nil {
		logger.Fatalf(context.Background(), "[decider] gate boot failed: %v", err)
	}
}
