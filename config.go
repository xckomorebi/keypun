package main

import (
	"fmt"
	"regexp"
	"strings"

	"github.com/BurntSushi/toml"
)

// TargetCombo is a mapping *value*: the combo to synthesize on the output
// side. Unlike a trigger Combo, its modifiers are not pre-expanded to L/R
// bits - xkeysnail resolves generic modifiers (e.g. plain "Ctrl") against
// whatever is already held at send time, and so do we (see sendCombo in
// engine.go).
type TargetCombo struct {
	Reqs []ModReq
	Key  uint16
}

type ActionKind int

const (
	ActPassthrough ActionKind = iota
	ActTap
	ActMacro
	ActExec
)

type Action struct {
	Kind ActionKind
	Taps []TargetCombo // one entry for ActTap, N for ActMacro
	Exec []string
}

// Combo is a mapping *key*: the trigger side, always fully expanded to
// exact L/R modifier bits (mirroring xkeysnail's define_keymap expand()),
// so lookup is a plain map hit.
type Combo struct {
	Mods Mod
	Key  uint16
}

type Layer struct {
	Name    string
	Match   *regexp.Regexp
	Exclude *regexp.Regexp
	Map     map[Combo]Action
}

// matches reports whether this layer applies to any of the focused window's
// candidate class names. Match succeeds if any candidate matches; Exclude
// rejects if any candidate matches.
func (l *Layer) matches(classes ...string) bool {
	if l.Match != nil {
		matched := false
		for _, c := range classes {
			if l.Match.MatchString(c) {
				matched = true
				break
			}
		}
		if !matched {
			return false
		}
	}
	if l.Exclude != nil {
		for _, c := range classes {
			if l.Exclude.MatchString(c) {
				return false
			}
		}
	}
	return true
}

type Config struct {
	Layers []Layer
}

type rawLayer struct {
	Name    string                 `toml:"name"`
	Match   interface{}            `toml:"match"`
	Exclude interface{}            `toml:"exclude"`
	Map     map[string]interface{} `toml:"map"`
}

type rawConfig struct {
	Sets  map[string][]string `toml:"sets"`
	Layer []rawLayer          `toml:"layer"`
}

func LoadConfig(path string) (*Config, error) {
	var raw rawConfig
	if _, err := toml.DecodeFile(path, &raw); err != nil {
		return nil, fmt.Errorf("decode %s: %w", path, err)
	}

	cfg := &Config{}
	for _, rl := range raw.Layer {
		layer := Layer{Name: rl.Name, Map: make(map[Combo]Action, len(rl.Map))}

		var err error
		if layer.Match, err = compilePattern(rl.Match, raw.Sets); err != nil {
			return nil, fmt.Errorf("layer %q: match: %w", rl.Name, err)
		}
		if layer.Exclude, err = compilePattern(rl.Exclude, raw.Sets); err != nil {
			return nil, fmt.Errorf("layer %q: exclude: %w", rl.Name, err)
		}

		for keyStr, rawAction := range rl.Map {
			reqs, key, err := ParseCombo(keyStr)
			if err != nil {
				return nil, fmt.Errorf("layer %q: map key %q: %w", rl.Name, keyStr, err)
			}
			action, err := normalizeAction(rawAction)
			if err != nil {
				return nil, fmt.Errorf("layer %q: map[%q]: %w", rl.Name, keyStr, err)
			}
			for _, combo := range expandTriggerCombos(reqs, key) {
				layer.Map[combo] = action
			}
		}

		cfg.Layers = append(cfg.Layers, layer)
	}
	return cfg, nil
}

// compilePattern resolves a match/exclude TOML value (absent, a bare
// string, or an array of strings) into a compiled, case-insensitive,
// fully-anchored regexp - or nil if the value was absent, meaning "always
// matches" for Match and "never excludes" for Exclude.
//
// Every fragment (a literal set member or an inline string) is spliced
// into the alternation as-is rather than being regex-escaped. This
// mirrors kinto.py's own "^"+name+"$" construction, including its one
// deliberate use of a real wildcard (the "qemu-system-.*" remote-desktop
// entry) - plain names have no regex metacharacters, so they behave as
// exact (case-insensitive) matches either way.
func compilePattern(v interface{}, sets map[string][]string) (*regexp.Regexp, error) {
	frags, err := expandFrags(v, sets)
	if err != nil {
		return nil, err
	}
	if len(frags) == 0 {
		return nil, nil
	}
	return regexp.Compile("(?i)^(?:" + strings.Join(frags, "|") + ")$")
}

func expandFrags(v interface{}, sets map[string][]string) ([]string, error) {
	switch t := v.(type) {
	case nil:
		return nil, nil
	case string:
		return expandOne(t, sets)
	case []interface{}:
		var out []string
		for _, e := range t {
			s, ok := e.(string)
			if !ok {
				return nil, fmt.Errorf("expected string, got %T", e)
			}
			frags, err := expandOne(s, sets)
			if err != nil {
				return nil, err
			}
			out = append(out, frags...)
		}
		return out, nil
	}
	return nil, fmt.Errorf("expected string or array of strings, got %T", v)
}

func expandOne(s string, sets map[string][]string) ([]string, error) {
	if name, ok := strings.CutPrefix(s, "$"); ok {
		frags, ok := sets[name]
		if !ok {
			return nil, fmt.Errorf("unknown set %q", name)
		}
		return frags, nil
	}
	return []string{s}, nil
}

func normalizeAction(v interface{}) (Action, error) {
	switch t := v.(type) {
	case string:
		if t == "passthrough" {
			return Action{Kind: ActPassthrough}, nil
		}
		tap, err := parseTargetCombo(t)
		if err != nil {
			return Action{}, err
		}
		return Action{Kind: ActTap, Taps: []TargetCombo{tap}}, nil

	case []interface{}:
		taps := make([]TargetCombo, 0, len(t))
		for _, e := range t {
			s, ok := e.(string)
			if !ok {
				return Action{}, fmt.Errorf("macro step must be a string, got %T", e)
			}
			tap, err := parseTargetCombo(s)
			if err != nil {
				return Action{}, err
			}
			taps = append(taps, tap)
		}
		return Action{Kind: ActMacro, Taps: taps}, nil

	case map[string]interface{}:
		execRaw, ok := t["exec"]
		if !ok {
			return Action{}, fmt.Errorf("inline table action must set 'exec'")
		}
		items, ok := execRaw.([]interface{})
		if !ok {
			return Action{}, fmt.Errorf("'exec' must be an array of strings")
		}
		cmd := make([]string, 0, len(items))
		for _, it := range items {
			s, ok := it.(string)
			if !ok {
				return Action{}, fmt.Errorf("'exec' entries must be strings, got %T", it)
			}
			cmd = append(cmd, s)
		}
		return Action{Kind: ActExec, Exec: cmd}, nil
	}
	return Action{}, fmt.Errorf("unsupported action shape %T", v)
}

func parseTargetCombo(s string) (TargetCombo, error) {
	reqs, key, err := ParseCombo(s)
	if err != nil {
		return TargetCombo{}, err
	}
	return TargetCombo{Reqs: reqs, Key: key}, nil
}

// expandTriggerCombos expands a raw modifier-requirement list into every
// concrete (fully L/R-specific) trigger Combo it denotes - the equivalent
// of xkeysnail's define_keymap expand(): a bare "Super" expands to both
// LSuper and RSuper variants, while "LSuper"/"RSuper" stay pinned. Repeated
// requirements for the same family (accidental or not) are deduplicated
// before the cartesian product, so they can never conjure a bogus
// "LSuper+RSuper simultaneously" combo.
func expandTriggerCombos(reqs []ModReq, key uint16) []Combo {
	base := Mod(0)
	seenFamily := map[Mod]bool{}
	var families []Mod
	for _, r := range reqs {
		if r.generic {
			if !seenFamily[r.bits] {
				seenFamily[r.bits] = true
				families = append(families, r.bits)
			}
		} else {
			base |= r.bits
		}
	}

	combos := []Mod{base}
	for _, fam := range families {
		var next []Mod
		for _, c := range combos {
			for _, bit := range splitFamily(fam) {
				next = append(next, c|bit)
			}
		}
		combos = next
	}

	out := make([]Combo, len(combos))
	for i, m := range combos {
		out[i] = Combo{Mods: m, Key: key}
	}
	return out
}

func splitFamily(f Mod) []Mod {
	var out []Mod
	for _, b := range []Mod{ModLCtrl, ModRCtrl, ModLAlt, ModRAlt, ModLShift, ModRShift, ModLSuper, ModRSuper} {
		if f&b != 0 {
			out = append(out, b)
		}
	}
	return out
}
