// Package enrich's classifier.go owns squawkd's configurable
// operator-text → category classifier. The on-disk form lives in the
// unified config file under "classifications"; NewClassifier compiles it
// once at startup into an immutable, goroutine-safe Classifier.
//
// Two inputs feed the classifier:
//
//   - hex_overrides: a hex → category map for one-off airframe IDs that
//     can't be inferred from operator text (e.g. a confirmed LAPD ship
//     whose registered owner string is anonymous).
//   - rules: an ordered list of (name, match_operator, exclude_operator,
//     regions) records. First rule whose match_operator hits — and whose
//     exclude_operator does not, and whose regions overlap with the
//     airframe's current position (if any) — wins. Order is significant.
//
// Rules with empty regions are global. Rules with non-empty regions only
// fire when the airframe is currently inside one of the named GeoJSON
// regions (see internal/regions). This lets you scope a category like
// "LASD" so it only applies to airframes flying over LA County, while a
// global "police" rule continues to catch generic law-enforcement text
// elsewhere.
package enrich

import (
	"fmt"
	"regexp"
	"strings"
)

// RuleSpec is the JSON form of one classification rule. See the package
// doc for matching semantics.
type RuleSpec struct {
	Name            string   `json:"name"`
	MatchOperator   string   `json:"match_operator"`
	ExcludeOperator string   `json:"exclude_operator,omitempty"`
	Regions         []string `json:"regions,omitempty"`
}

// ClassificationsSpec is the on-disk form of the classifier configuration:
// an ordered rule list plus a hex → category override map. Nil/empty Rules
// is treated by config.Load as "section absent → seed defaults"; an
// explicit empty slice means "user disabled all rules" and is respected.
type ClassificationsSpec struct {
	Rules        []RuleSpec        `json:"rules"`
	HexOverrides map[string]string `json:"hex_overrides,omitempty"`
}

// Classifier is the compiled, immutable form of a ClassificationsSpec.
// Built once at startup; safe for concurrent use.
type Classifier struct {
	rules        []compiledRule
	hexOverrides map[string]string
}

type compiledRule struct {
	name            string
	matchOperator   *regexp.Regexp
	excludeOperator *regexp.Regexp
	regions         map[string]struct{} // empty → global rule
}

// NewClassifier compiles a spec into a Classifier. Returns the first
// rule-compile error it hits, naming the offending rule so the user can
// fix the config without grepping line numbers.
func NewClassifier(spec ClassificationsSpec) (*Classifier, error) {
	c := &Classifier{
		hexOverrides: make(map[string]string, len(spec.HexOverrides)),
	}
	for hex, cat := range spec.HexOverrides {
		h := strings.ToLower(strings.TrimSpace(hex))
		if h == "" {
			continue
		}
		c.hexOverrides[h] = cat
	}
	for i, r := range spec.Rules {
		name := strings.TrimSpace(r.Name)
		if name == "" {
			return nil, fmt.Errorf("classifications.rules[%d]: name is empty", i)
		}
		if strings.TrimSpace(r.MatchOperator) == "" {
			return nil, fmt.Errorf("classifications.rules[%d] (%q): match_operator is empty", i, name)
		}
		mre, err := regexp.Compile("(?i)" + r.MatchOperator)
		if err != nil {
			return nil, fmt.Errorf("classifications.rules[%d] (%q): match_operator: %w", i, name, err)
		}
		var xre *regexp.Regexp
		if strings.TrimSpace(r.ExcludeOperator) != "" {
			xre, err = regexp.Compile("(?i)" + r.ExcludeOperator)
			if err != nil {
				return nil, fmt.Errorf("classifications.rules[%d] (%q): exclude_operator: %w", i, name, err)
			}
		}
		regSet := make(map[string]struct{}, len(r.Regions))
		for _, n := range r.Regions {
			if t := strings.TrimSpace(n); t != "" {
				regSet[t] = struct{}{}
			}
		}
		c.rules = append(c.rules, compiledRule{
			name:            name,
			matchOperator:   mre,
			excludeOperator: xre,
			regions:         regSet,
		})
	}
	return c, nil
}

// RuleCount returns the number of compiled rules — used by main.go to log
// classifier size at startup.
func (c *Classifier) RuleCount() int { return len(c.rules) }

// HexOverrideCount returns the number of hex → category overrides.
func (c *Classifier) HexOverrideCount() int { return len(c.hexOverrides) }

// KnownCategory returns a category for a specific hex address. It checks
// configurable hex_overrides first, then falls back to the immutable
// military hex blocks (US DoD, UK MoD, German military, etc.) hard-coded
// in known.go — those are international convention, not user-tunable.
// Returns "" if neither matches.
func (c *Classifier) KnownCategory(hex string) string {
	hex = strings.ToLower(strings.TrimSpace(hex))
	if hex == "" {
		return ""
	}
	if cat, ok := c.hexOverrides[hex]; ok {
		return cat
	}
	return militaryHexBlock(hex)
}

// Classify runs the operator-text rule list against the given blob.
// activeRegions is the set of region names containing the airframe's
// current position; pass nil when no positional context is available — in
// that case only global rules (empty regions field) can fire.
//
// Returns the first matching rule's name, or "" if nothing matched.
func (c *Classifier) Classify(text string, activeRegions []string) string {
	if text == "" {
		return ""
	}
	s := strings.ToLower(text)
	for _, r := range c.rules {
		if !r.matchOperator.MatchString(s) {
			continue
		}
		if r.excludeOperator != nil && r.excludeOperator.MatchString(s) {
			continue
		}
		if len(r.regions) > 0 {
			matched := false
			for _, ar := range activeRegions {
				if _, ok := r.regions[ar]; ok {
					matched = true
					break
				}
			}
			if !matched {
				continue
			}
		}
		return r.name
	}
	return ""
}

// DefaultClassifications returns the rule set + hex overrides used when
// the config file lacks a "classifications" section (fresh install or
// upgrade from a pre-1.2 config). These reproduce the hardcoded patterns
// from squawkd ≤ 1.1, with one fix: "DHS Operations, LLC" — a private
// US logistics firm that incorrectly tripped \bdhs\b — is excluded from
// the federal non-civilian rule.
func DefaultClassifications() ClassificationsSpec {
	return ClassificationsSpec{
		Rules: []RuleSpec{
			{
				Name:          "fire",
				MatchOperator: `\bfire\b|cal ?fire|forest service|\busfs\b|aerial firefight|tanker \d+`,
			},
			{
				Name:            "federal non-civilian",
				MatchOperator:   `\bcbp\b|customs and border|u\.?s\.? customs|border patrol|\bice\b|immigration and customs|\bhsi\b|homeland security|\bdhs\b|\bfbi\b|federal bureau of investigation|\bdea\b|drug enforcement|\batf\b|alcohol,? tobacco|\busms\b|u\.?s\.? marshals|\busss\b|secret service|federal air marshal|\bnoaa\b|national oceanic|\bnasa\b`,
				ExcludeOperator: `dhs operations`,
			},
			{
				Name:          "police",
				MatchOperator: `\bpolice\b|sheriff|highway patrol|\blapd\b|\blasd\b|\bchp\b|law enforcement`,
			},
			{
				Name:          "military",
				MatchOperator: `\bair ?force\b|\barmy\b|\bnavy\b|marine corps|coast guard|national guard|\busaf\b|\busmc\b|\busn\b|\buscg\b|\bmilitary\b|\bnato\b|royal air force|\braf\b|bundeswehr|luftwaffe|jasdf|jgsdf|defense forces|ministry of defen[cs]e|dept\.? of defen[cs]e`,
			},
			{
				Name:          "cargo",
				MatchOperator: `\bcargo\b|\bfreight\b|\bexpress\b|\blogistics\b|kalitta|atlas air|cargolux|fedex|ups airlines|\bdhl\b|nippon cargo|polar air cargo|ameriflight`,
			},
		},
		HexOverrides: map[string]string{
			// LAPD Air Support Division — confirmed via FlightAware.
			"a1f48f": "police",
		},
	}
}
