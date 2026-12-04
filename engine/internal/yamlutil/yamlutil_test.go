package yamlutil

import (
	"strings"
	"testing"
	"time"

	"go.yaml.in/yaml/v3"
)

func TestParseDuration(t *testing.T) {
	for in, want := range map[string]time.Duration{
		"90s": 90 * time.Second, "30m": 30 * time.Minute, "48h": 48 * time.Hour, "2d": 48 * time.Hour,
		"1h30m": 90 * time.Minute, "60": time.Minute, "2s": 2 * time.Second,
	} {
		if got, err := ParseDuration(in); err != nil || got != want {
			t.Errorf("ParseDuration(%q) = %v, %v", in, got, err)
		}
	}
	for _, bad := range []string{"", "2w", "soon", "1.5d"} {
		if _, err := ParseDuration(bad); err == nil {
			t.Errorf("ParseDuration(%q) accepted", bad)
		}
	}
}

type item struct {
	A int `yaml:"a"`
}

func TestNamedKeepsOrderAndIsStrict(t *testing.T) {
	var m Named[item]
	if err := yaml.Unmarshal([]byte("z: {a: 1}\nb: {a: 2}\nm: {a: 3}\n"), &m); err != nil {
		t.Fatal(err)
	}
	if strings.Join(m.Names(), ",") != "z,b,m" {
		t.Errorf("order = %v", m.Names())
	}
	if v, ok := m.Get("b"); !ok || v.A != 2 {
		t.Errorf("Get(b) = %v, %v", v, ok)
	}
	for src, want := range map[string]string{
		"z: {a: 1, extra: 2}\n":  "field extra not found",
		"z: {a: 1}\nz: {a: 2}\n": "defined twice",
		"[1, 2]\n":               "want a mapping",
	} {
		var m Named[item]
		if err := yaml.Unmarshal([]byte(src), &m); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q: err = %v, want %q", src, err, want)
		}
	}
}

func TestDurationYAML(t *testing.T) {
	var v struct {
		D Duration `yaml:"d"`
	}
	if err := yaml.Unmarshal([]byte("d: 3d\n"), &v); err != nil || v.D.D() != 72*time.Hour {
		t.Errorf("3d = %v, %v", v.D.D(), err)
	}
	if err := yaml.Unmarshal([]byte("d: [1]\n"), &v); err == nil {
		t.Error("a list accepted as a duration")
	}
}
