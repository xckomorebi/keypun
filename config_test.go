package main

import (
	"reflect"
	"testing"
)

func mustLoadKeymap(t *testing.T) *Config {
	t.Helper()
	cfg, err := LoadConfig("keymap.toml")
	if err != nil {
		t.Fatalf("LoadConfig(keymap.toml): %v", err)
	}
	return cfg
}

func layerNamed(t *testing.T, cfg *Config, name string) *Layer {
	t.Helper()
	for i := range cfg.Layers {
		if cfg.Layers[i].Name == name {
			return &cfg.Layers[i]
		}
	}
	t.Fatalf("no layer named %q", name)
	return nil
}

func mustCombo(t *testing.T, s string) Combo {
	t.Helper()
	reqs, key, err := ParseCombo(s)
	if err != nil {
		t.Fatalf("ParseCombo(%q): %v", s, err)
	}
	combos := expandTriggerCombos(reqs, key)
	if len(combos) != 1 {
		t.Fatalf("ParseCombo(%q) expanded to %d combos, want exactly 1 (use an L/R-specific modifier)", s, len(combos))
	}
	return combos[0]
}

func TestLoadKeymapParsesAllLayers(t *testing.T) {
	cfg := mustLoadKeymap(t)
	const want = 11
	if len(cfg.Layers) != want {
		t.Fatalf("got %d layers, want %d", len(cfg.Layers), want)
	}
}

func TestLayerMatchesAnyWindowClassCandidate(t *testing.T) {
	cfg := mustLoadKeymap(t)
	dolphin := layerNamed(t, cfg, "Dolphin overrides")
	// KWin Wayland exposes both resourceName ("dolphin") and resourceClass
	// ("org.kde.dolphin"); either candidate matching is enough.
	if !dolphin.matches("org.kde.dolphin", "dolphin") {
		t.Errorf("Dolphin overrides should match via resourceName candidate %q", "dolphin")
	}
	if dolphin.matches("org.kde.konsole", "konsole") {
		t.Errorf("Dolphin overrides should not match Konsole")
	}

	gui := layerNamed(t, cfg, "General GUI")
	if gui.matches("org.kde.konsole", "konsole") {
		t.Errorf("General GUI should exclude Konsole (one candidate matches $terminals)")
	}
	if !gui.matches("org.kde.dolphin", "dolphin") {
		t.Errorf("General GUI should match Dolphin")
	}
}

func TestWindowClassCandidates(t *testing.T) {
	cases := []struct {
		class, name string
		want        []string
	}{
		{"org.kde.konsole", "konsole", []string{"konsole", "org.kde.konsole"}},
		{"Alacritty", "alacritty", []string{"alacritty", "Alacritty"}},
		{"same", "same", []string{"same"}},
		{"", "konsole", []string{"konsole"}},
		{"org.kde.konsole", "", []string{"org.kde.konsole"}},
		{"", "", nil},
	}
	for _, c := range cases {
		got := windowClassCandidates(c.class, c.name)
		if !reflect.DeepEqual(got, c.want) {
			t.Errorf("windowClassCandidates(%q, %q) = %v, want %v", c.class, c.name, got, c.want)
		}
	}
}

func TestDolphinOverridesBothSuperSides(t *testing.T) {
	cfg := mustLoadKeymap(t)
	layer := layerNamed(t, cfg, "Dolphin overrides")

	for _, side := range []string{"LSuper-KEY_2", "RSuper-KEY_2"} {
		combo := mustCombo(t, side)
		act, ok := layer.Map[combo]
		if !ok {
			t.Fatalf("Dolphin overrides missing trigger %s (generic Super- should expand to both sides)", side)
		}
		if act.Kind != ActTap || len(act.Taps) != 1 || act.Taps[0].Key != Key3 || len(act.Taps[0].Reqs) != 1 || !act.Taps[0].Reqs[0].generic || act.Taps[0].Reqs[0].bits != FamilyCtrl {
			t.Fatalf("Dolphin overrides %s -> unexpected action %+v, want a tap of generic Ctrl-KEY_3", side, act)
		}
	}
}

func TestGeneralGUIExcludesTerminalsButNotDolphin(t *testing.T) {
	cfg := mustLoadKeymap(t)
	layer := layerNamed(t, cfg, "General GUI")

	for _, wmClass := range []string{"konsole", "kitty", "alacritty", "qemu-system-x86_64", "virtualbox machine"} {
		if layer.matches(wmClass) {
			t.Errorf("General GUI should exclude wm_class %q (it's a terminal/remote), but matched", wmClass)
		}
	}
	for _, wmClass := range []string{"dolphin", "google-chrome", "some-random-app"} {
		if !layer.matches(wmClass) {
			t.Errorf("General GUI should match wm_class %q, but did not", wmClass)
		}
	}
}

// TestLayerPriorityDolphinBeforeGeneralFileManagers pins down the
// ordering guarantee the whole priority engine depends on: "Dolphin
// overrides" must be walked before "General File Managers" so its
// Super-KEY_2/KEY_3 overrides win even though Dolphin's wm_class matches
// both layers' conditions.
func TestLayerPriorityDolphinBeforeGeneralFileManagers(t *testing.T) {
	cfg := mustLoadKeymap(t)
	dolphinIdx, filemanagersIdx := -1, -1
	for i := range cfg.Layers {
		switch cfg.Layers[i].Name {
		case "Dolphin overrides":
			dolphinIdx = i
		case "General File Managers":
			filemanagersIdx = i
		}
	}
	if dolphinIdx == -1 || filemanagersIdx == -1 {
		t.Fatalf("could not find both layers: dolphin=%d filemanagers=%d", dolphinIdx, filemanagersIdx)
	}
	if dolphinIdx >= filemanagersIdx {
		t.Fatalf("Dolphin overrides (index %d) must come before General File Managers (index %d)", dolphinIdx, filemanagersIdx)
	}
	if !cfg.Layers[filemanagersIdx].matches("dolphin") {
		t.Fatalf("General File Managers should also match wm_class 'dolphin' (that's the whole point of the priority test)")
	}
}

func TestAltTabIsPassthrough(t *testing.T) {
	cfg := mustLoadKeymap(t)
	layer := layerNamed(t, cfg, "General GUI")
	combo := mustCombo(t, "LAlt-Tab")
	act, ok := layer.Map[combo]
	if !ok {
		t.Fatalf("General GUI missing Alt-Tab trigger")
	}
	if act.Kind != ActPassthrough {
		t.Fatalf("Alt-Tab -> %+v, want ActPassthrough (must stay held/cycling, not tap)", act)
	}
}

func TestGlobalLauncherHotkeys(t *testing.T) {
	cfg := mustLoadKeymap(t)
	layer := layerNamed(t, cfg, "Global")
	if layer.Match != nil || layer.Exclude != nil {
		t.Fatalf("Global layer must match unconditionally (condition=None in kinto.py)")
	}
	combo := mustCombo(t, "LC-Key_1")
	act, ok := layer.Map[combo]
	if !ok {
		t.Fatalf("Global missing LC-Key_1")
	}
	if act.Kind != ActExec || len(act.Exec) == 0 {
		t.Fatalf("LC-Key_1 -> %+v, want an exec action", act)
	}
}
