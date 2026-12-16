package utils

import (
	"strings"
	"testing"
)

func TestGetRemoteConfigForFile(t *testing.T) {
	ConfigureRemoteConfigForFile("full.json", "https://github.com/acme/configs/", "/markets/full.json")
	ConfigureRemoteConfigForFile("norepo.json", "", "markets/norepo.json")
	ConfigureRemoteConfigForFile("nopath.json", "acme/configs", "")

	target, err := getRemoteConfigForFile("full.json")
	if err != nil {
		t.Fatalf("full.json: %v", err)
	}
	if target.repo != "acme/configs" || target.path != "markets/full.json" {
		t.Errorf("full.json resolved to %+v", target)
	}

	for _, name := range []string{"norepo.json", "nopath.json", "unregistered.json"} {
		if _, err := getRemoteConfigForFile(name); err == nil {
			t.Errorf("%s: no error although its location is incomplete", name)
		}
	}
}

func TestReadFileFailsWithoutLocation(t *testing.T) {
	_, err := ReadFile("unregistered.json", "")
	if err == nil || !strings.Contains(err.Error(), "unregistered.json") {
		t.Errorf("ReadFile error = %v, want one naming the file", err)
	}
}
