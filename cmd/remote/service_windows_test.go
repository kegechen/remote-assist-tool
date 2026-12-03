//go:build windows

package main

import (
	"reflect"
	"testing"
)

func TestBuildAndSplitServiceRunArgs(t *testing.T) {
	shareArgs := []string{"share", "--new-instance", "--enable-desktop", "--server", "relay.example.com:8443"}
	got := buildServiceRunArgs("MySvc", shareArgs)
	want := []string{"service", "run", "--name", "MySvc", "--", "share", "--new-instance", "--enable-desktop", "--server", "relay.example.com:8443"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("buildServiceRunArgs = %v, want %v", got, want)
	}

	name, parsed := splitServiceRunArgs(got[2:])
	if name != "MySvc" {
		t.Fatalf("svcName = %q, want MySvc", name)
	}
	if !reflect.DeepEqual(parsed, shareArgs) {
		t.Fatalf("shareArgs = %v, want %v", parsed, shareArgs)
	}
}

func TestSplitServiceRunArgsDefaultsAndEqualsForm(t *testing.T) {
	name, parsed := splitServiceRunArgs([]string{"--name=CustomSvc", "--", "share", "--enable-desktop"})
	if name != "CustomSvc" {
		t.Fatalf("svcName = %q, want CustomSvc", name)
	}
	if !reflect.DeepEqual(parsed, []string{"share", "--enable-desktop"}) {
		t.Fatalf("shareArgs = %v", parsed)
	}

	name2, parsed2 := splitServiceRunArgs([]string{"share", "--new-instance"})
	if name2 != defaultWinServiceName {
		t.Fatalf("default svcName = %q, want %q", name2, defaultWinServiceName)
	}
	if !reflect.DeepEqual(parsed2, []string{"share", "--new-instance"}) {
		t.Fatalf("parsed2 = %v", parsed2)
	}
}
