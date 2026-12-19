package inventory

import (
	"fmt"
	"math"
	"math/rand/v2"
	"slices"
	"strconv"
	"strings"

	"github.com/AR-IMMS/ar-imms-infra/tools/chaos-runner/internal/scenario"
)

const (
	OpIn           = "In"
	OpNotIn        = "NotIn"
	OpExists       = "Exists"
	OpDoesNotExist = "DoesNotExist"
	OpContains     = "Contains"
)

// MatchExpression defines a set-based predicate on labels or tags.
type MatchExpression struct {
	Key      string
	Operator string
	Values   []string
}

// Selector matches nodes of Kind by labels, expressions, and subset picking rules.
type Selector struct {
	Kind             string
	MatchLabels      map[string]string
	MatchExpressions []MatchExpression
	Pick             string
	MinMatches       int
}

// SelectorFromSpec converts a scenario.TargetSpec into an inventory.Selector.
func SelectorFromSpec(spec scenario.TargetSpec) Selector {
	exprs := make([]MatchExpression, 0, len(spec.MatchExpressions))
	for _, e := range spec.MatchExpressions {
		exprs = append(exprs, MatchExpression{
			Key:      e.Key,
			Operator: e.Operator,
			Values:   append([]string(nil), e.Values...),
		})
	}
	labels := make(map[string]string, len(spec.MatchLabels))
	for k, v := range spec.MatchLabels {
		labels[k] = v
	}
	return Selector{
		Kind:             spec.Kind,
		MatchLabels:      labels,
		MatchExpressions: exprs,
		Pick:             spec.Pick,
		MinMatches:       spec.MinMatches,
	}
}

// ParseSimpleSelector parses a comma-separated "key=value" string for CLI resolution.
func ParseSimpleSelector(kind, expr string) (Selector, error) {
	sel := Selector{
		Kind:        kind,
		MatchLabels: make(map[string]string),
		Pick:        "all",
	}
	if strings.TrimSpace(expr) == "" {
		return sel, nil
	}
	for _, part := range strings.Split(expr, ",") {
		k, v, ok := strings.Cut(strings.TrimSpace(part), "=")
		if !ok || strings.TrimSpace(k) == "" {
			return Selector{}, fmt.Errorf("invalid selector term %q: want key=value", part)
		}
		sel.MatchLabels[strings.TrimSpace(k)] = strings.TrimSpace(v)
	}
	return sel, nil
}

// Resolve returns matching TargetRefs from inv, honoring pick and min_matches.
func (inv *Inventory) Resolve(sel Selector, rng *rand.Rand) ([]TargetRef, error) {
	candidates, err := inv.candidatesForKind(sel.Kind)
	if err != nil {
		return nil, err
	}

	var matched []TargetRef
	for _, c := range candidates {
		ok, err := matchesSelector(c, sel)
		if err != nil {
			return nil, err
		}
		if ok {
			matched = append(matched, c)
		}
	}

	picked, err := applyPick(matched, sel.Pick, rng)
	if err != nil {
		return nil, err
	}
	if sel.MinMatches > 0 && len(picked) < sel.MinMatches {
		return nil, fmt.Errorf("selector kind=%s labels=%v matched %d nodes, want at least %d",
			sel.Kind, sel.MatchLabels, len(picked), sel.MinMatches)
	}
	return picked, nil
}

func (inv *Inventory) candidatesForKind(kind string) ([]TargetRef, error) {
	switch kind {
	case KindHost:
		out := make([]TargetRef, 0, len(inv.Hosts))
		for _, h := range inv.Hosts {
			out = append(out, TargetRef{
				Kind:   KindHost,
				Name:   h.Name,
				Host:   h.Name,
				NodeID: h.NodeID,
				Labels: cloneMap(h.Labels.Values),
				Tags:   append([]string(nil), h.Labels.Tags...),
			})
		}
		return out, nil
	case KindContainer:
		out := make([]TargetRef, 0, len(inv.Containers))
		for _, c := range inv.Containers {
			res := c.Resolve
			var netRef *NetworkRef
			if c.Network != nil {
				cp := *c.Network
				netRef = &cp
			}
			var nodeID string
			if h, ok := inv.HostByName(c.Host); ok {
				nodeID = h.NodeID
			}
			out = append(out, TargetRef{
				Kind:      KindContainer,
				Name:      c.Name,
				Host:      c.Host,
				NodeID:    nodeID,
				Resolve:   &res,
				Labels:    cloneMap(c.Labels.Values),
				Tags:      append([]string(nil), c.Labels.Tags...),
				Endpoints: cloneMap(c.Endpoints),
				Network:   netRef,
			})
		}
		return out, nil
	case KindService:
		out := make([]TargetRef, 0, len(inv.Services))
		for _, s := range inv.Services {
			var nodeID string
			if h, ok := inv.HostByName(s.Host); ok {
				nodeID = h.NodeID
			}
			out = append(out, TargetRef{
				Kind:      KindService,
				Name:      s.Name,
				Host:      s.Host,
				NodeID:    nodeID,
				Labels:    cloneMap(s.Labels.Values),
				Tags:      append([]string(nil), s.Labels.Tags...),
				Endpoints: cloneMap(s.Endpoints),
			})
		}
		return out, nil
	default:
		return nil, fmt.Errorf("unknown target kind %q", kind)
	}
}

func matchesSelector(t TargetRef, sel Selector) (bool, error) {
	for k, want := range sel.MatchLabels {
		if k == "tags" {
			if !slices.Contains(t.Tags, want) {
				return false, nil
			}
			continue
		}
		got, ok := t.Labels[k]
		if !ok && k == "node_id" && t.NodeID != "" {
			got, ok = t.NodeID, true
		}
		if !ok || got != want {
			return false, nil
		}
	}
	for _, expr := range sel.MatchExpressions {
		ok, err := matchesExpr(t, expr)
		if err != nil {
			return false, err
		}
		if !ok {
			return false, nil
		}
	}
	return true, nil
}

func matchesExpr(t TargetRef, expr MatchExpression) (bool, error) {
	switch expr.Operator {
	case OpIn:
		if expr.Key == "tags" {
			for _, v := range expr.Values {
				if slices.Contains(t.Tags, v) {
					return true, nil
				}
			}
			return false, nil
		}
		v, ok := t.Labels[expr.Key]
		return ok && slices.Contains(expr.Values, v), nil
	case OpNotIn:
		if expr.Key == "tags" {
			for _, v := range expr.Values {
				if slices.Contains(t.Tags, v) {
					return false, nil
				}
			}
			return true, nil
		}
		v, ok := t.Labels[expr.Key]
		return !ok || !slices.Contains(expr.Values, v), nil
	case OpExists:
		if expr.Key == "tags" {
			return len(t.Tags) > 0, nil
		}
		_, ok := t.Labels[expr.Key]
		return ok, nil
	case OpDoesNotExist:
		if expr.Key == "tags" {
			return len(t.Tags) == 0, nil
		}
		_, ok := t.Labels[expr.Key]
		return !ok, nil
	case OpContains:
		if expr.Key != "tags" {
			return false, fmt.Errorf("operator Contains is only supported for key 'tags', got %q", expr.Key)
		}
		for _, want := range expr.Values {
			if !slices.Contains(t.Tags, want) {
				return false, nil
			}
		}
		return true, nil
	default:
		return false, fmt.Errorf("unknown match_expression operator %q", expr.Operator)
	}
}

func applyPick(matched []TargetRef, pick string, rng *rand.Rand) ([]TargetRef, error) {
	pick = strings.TrimSpace(pick)
	if pick == "" || pick == "all" || len(matched) == 0 {
		return matched, nil
	}
	if rng == nil {
		rng = rand.New(rand.NewPCG(1, 2))
	}

	shuffled := append([]TargetRef(nil), matched...)
	rng.Shuffle(len(shuffled), func(i, j int) {
		shuffled[i], shuffled[j] = shuffled[j], shuffled[i]
	})

	switch {
	case pick == "one":
		return shuffled[:1], nil
	case strings.HasPrefix(pick, "random:"):
		n, err := strconv.Atoi(strings.TrimPrefix(pick, "random:"))
		if err != nil || n <= 0 {
			return nil, fmt.Errorf("invalid pick %q", pick)
		}
		if n > len(shuffled) {
			n = len(shuffled)
		}
		return shuffled[:n], nil
	case strings.HasPrefix(pick, "percent:"):
		p, err := strconv.ParseFloat(strings.TrimPrefix(pick, "percent:"), 64)
		if err != nil || p <= 0 || p > 100 {
			return nil, fmt.Errorf("invalid pick %q", pick)
		}
		n := int(math.Ceil(float64(len(shuffled)) * (p / 100.0)))
		if n < 1 {
			n = 1
		}
		if n > len(shuffled) {
			n = len(shuffled)
		}
		return shuffled[:n], nil
	default:
		return nil, fmt.Errorf("unknown pick mode %q", pick)
	}
}

func cloneMap(src map[string]string) map[string]string {
	if len(src) == 0 {
		return nil
	}
	dst := make(map[string]string, len(src))
	for k, v := range src {
		dst[k] = v
	}
	return dst
}
