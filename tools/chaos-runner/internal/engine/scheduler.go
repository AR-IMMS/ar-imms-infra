package engine

import (
	"fmt"
	"math/rand/v2"
	"strings"

	"github.com/AR-IMMS/ar-imms-infra/tools/chaos-runner/internal/scenario"
)

// ScheduledItem represents one concrete experiment run in the execution schedule.
type ScheduledItem struct {
	Instance    scenario.Instance
	RepeatIndex int
}

// Key returns the human-readable identifier used in manifests and logs.
func (s ScheduledItem) Key() string {
	return fmt.Sprintf("%s/%s/r%d", s.Instance.ScenarioID, s.Instance.VariantID, s.RepeatIndex)
}

// Schedule filters scenarios, expands variants, repeats them, and applies deterministic shuffling.
func Schedule(scenarios []scenario.Scenario, filter []string, repeat int, seed int64, shuffle bool) ([]ScheduledItem, error) {
	if repeat <= 0 {
		repeat = 1
	}

	byID := make(map[string]scenario.Scenario, len(scenarios))
	order := make([]string, 0, len(scenarios))
	for _, sc := range scenarios {
		byID[sc.Metadata.ID] = sc
		order = append(order, sc.Metadata.ID)
	}

	var selectedIDs []string
	if len(filter) == 0 || (len(filter) == 1 && strings.EqualFold(strings.TrimSpace(filter[0]), "all")) {
		selectedIDs = order
	} else {
		for _, id := range filter {
			trimmed := strings.TrimSpace(id)
			if trimmed == "" {
				continue
			}
			if _, ok := byID[trimmed]; !ok {
				return nil, fmt.Errorf("unknown scenario id %q", trimmed)
			}
			selectedIDs = append(selectedIDs, trimmed)
		}
	}

	var items []ScheduledItem
	for r := 0; r < repeat; r++ {
		for _, id := range selectedIDs {
			for _, inst := range byID[id].Expand() {
				items = append(items, ScheduledItem{
					Instance:    inst,
					RepeatIndex: r,
				})
			}
		}
	}

	if shuffle && len(items) > 1 {
		rng := rand.New(rand.NewPCG(uint64(seed), 0x517cc1b727220a95))
		rng.Shuffle(len(items), func(i, j int) {
			items[i], items[j] = items[j], items[i]
		})
	}
	return items, nil
}
