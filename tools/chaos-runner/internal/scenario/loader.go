package scenario

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"gopkg.in/yaml.v3"
)

// LoadFile parses a single scenario YAML file.
func LoadFile(path string) (Scenario, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return Scenario{}, fmt.Errorf("read scenario %s: %w", path, err)
	}
	var sc Scenario
	if err := yaml.Unmarshal(raw, &sc); err != nil {
		return Scenario{}, fmt.Errorf("parse scenario %s: %w", path, err)
	}
	return sc, nil
}

// LoadDir loads and validates all *.yaml / *.yml scenarios in dir, sorted by scenario ID.
func LoadDir(dir string, knownFaultTypes map[string]struct{}) ([]Scenario, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, fmt.Errorf("read scenarios dir %s: %w", dir, err)
	}
	var out []Scenario
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		ext := strings.ToLower(filepath.Ext(entry.Name()))
		if ext != ".yaml" && ext != ".yml" {
			continue
		}
		sc, err := LoadFile(filepath.Join(dir, entry.Name()))
		if err != nil {
			return nil, err
		}
		if err := sc.Validate(knownFaultTypes); err != nil {
			return nil, fmt.Errorf("scenario %s (%s): %w", entry.Name(), sc.Metadata.ID, err)
		}
		out = append(out, sc)
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].Metadata.ID < out[j].Metadata.ID
	})
	return out, nil
}

// Expand flattens a Scenario into one Instance per variant (or "default" if no variants exist).
func (s Scenario) Expand() []Instance {
	if len(s.Variants) == 0 {
		return []Instance{{
			ScenarioID:   s.Metadata.ID,
			ScenarioName: s.Metadata.Name,
			VariantID:    "default",
			VariantName:  s.Metadata.Name,
			Timeline:     s.Timeline,
			Load:         s.Load,
			Faults:       s.Faults,
			EffectChecks: s.EffectChecks,
			GroundTruth:  s.GroundTruth,
			HealthGate:   s.HealthGate,
		}}
	}
	out := make([]Instance, 0, len(s.Variants))
	for _, v := range s.Variants {
		loadCfg := s.Load
		if v.Load != nil {
			loadCfg = v.Load
		}
		gt := s.GroundTruth
		if v.GroundTruth != nil {
			gt = *v.GroundTruth
		}
		hg := s.HealthGate
		if v.HealthGate != nil {
			hg = *v.HealthGate
		}
		checks := append([]EffectCheckSpec(nil), s.EffectChecks...)
		checks = append(checks, v.EffectChecks...)
		vName := v.Name
		if vName == "" {
			vName = v.ID
		}
		out = append(out, Instance{
			ScenarioID:   s.Metadata.ID,
			ScenarioName: s.Metadata.Name,
			VariantID:    v.ID,
			VariantName:  vName,
			Timeline:     s.Timeline,
			Load:         loadCfg,
			Faults:       v.Faults,
			EffectChecks: checks,
			GroundTruth:  gt,
			HealthGate:   hg,
		})
	}
	return out
}

// Validate verifies scenario structure, timelines, fault types, and variant definitions.
func (s Scenario) Validate(knownFaultTypes map[string]struct{}) error {
	if s.APIVersion != ExpectedAPIVersion {
		return fmt.Errorf("apiVersion=%q, want %q", s.APIVersion, ExpectedAPIVersion)
	}
	if s.Kind != ExpectedKind {
		return fmt.Errorf("kind=%q, want %q", s.Kind, ExpectedKind)
	}
	if strings.TrimSpace(s.Metadata.ID) == "" {
		return fmt.Errorf("metadata.id is required")
	}
	if err := validatePhaseDurations(ModeFull, s.Timeline.Full); err != nil {
		return err
	}
	if err := validatePhaseDurations(ModeFastDemo, s.Timeline.FastDemo); err != nil {
		return err
	}
	if len(s.Variants) > 0 && len(s.Faults) > 0 {
		return fmt.Errorf("scenario cannot declare both top-level faults and variants")
	}

	variantIDs := make(map[string]struct{}, len(s.Variants))
	for _, v := range s.Variants {
		if strings.TrimSpace(v.ID) == "" {
			return fmt.Errorf("variant id is required")
		}
		if _, dup := variantIDs[v.ID]; dup {
			return fmt.Errorf("duplicate variant id %q", v.ID)
		}
		variantIDs[v.ID] = struct{}{}
	}

	for _, inst := range s.Expand() {
		if err := validateFaultList(inst.Faults, knownFaultTypes); err != nil {
			return fmt.Errorf("variant %q: %w", inst.VariantID, err)
		}
	}
	return nil
}

func validatePhaseDurations(mode string, pd PhaseDurations) error {
	if pd.Baseline.Duration <= 0 {
		return fmt.Errorf("timeline.%s.baseline must be > 0", mode)
	}
	if pd.Fault.Duration <= 0 {
		return fmt.Errorf("timeline.%s.fault must be > 0", mode)
	}
	if pd.Recovery.Duration <= 0 {
		return fmt.Errorf("timeline.%s.recovery must be > 0", mode)
	}
	return nil
}

func validateFaultList(faults []FaultSpec, knownFaultTypes map[string]struct{}) error {
	seen := make(map[string]struct{}, len(faults))
	for i, f := range faults {
		if strings.TrimSpace(f.ID) == "" {
			return fmt.Errorf("fault[%d].id is required", i)
		}
		if _, dup := seen[f.ID]; dup {
			return fmt.Errorf("duplicate fault id %q", f.ID)
		}
		seen[f.ID] = struct{}{}

		if strings.TrimSpace(f.Type) == "" {
			return fmt.Errorf("fault %q: type is required", f.ID)
		}
		if len(knownFaultTypes) > 0 {
			if _, ok := knownFaultTypes[f.Type]; !ok {
				return fmt.Errorf("fault %q: unknown fault type %q", f.ID, f.Type)
			}
		}
		if f.StartAfter.Duration < 0 {
			return fmt.Errorf("fault %q: start_after must be >= 0", f.ID)
		}
		if f.Duration.Duration < 0 {
			return fmt.Errorf("fault %q: duration must be >= 0", f.ID)
		}
		if strings.TrimSpace(f.Target.Kind) == "" {
			return fmt.Errorf("fault %q: target.kind is required", f.ID)
		}
	}
	return nil
}
