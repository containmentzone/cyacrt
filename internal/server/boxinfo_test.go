package server

import (
	"reflect"
	"testing"

	"github.com/containmentzone/cyacrt/internal/api"
	"github.com/containmentzone/cyacrt/internal/proxy"
)

func TestBoxInfo(t *testing.T) {
	got := boxInfo("dev", "example.com", proxy.Route{Ports: map[string]int{"pi": 8787}})
	want := api.BoxInfo{
		Name: "dev", Domain: "example.com", Internal: "dev.cyac.internal",
		Ports: map[string]api.BoxPort{"pi": {Port: 8787, Host: "pi.dev.example.com", URL: "https://pi.dev.example.com/"}},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got %+v, want %+v", got, want)
	}
	// Not exposed: still its names, and no ports.
	if got := boxInfo("dev", "example.com", proxy.Route{}); got.Ports == nil || len(got.Ports) != 0 {
		t.Errorf("unexposed: got ports %v, want {}", got.Ports)
	}
}
