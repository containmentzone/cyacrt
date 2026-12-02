package run

import (
	"errors"
	"os"
	"sync"
	"testing"

	"github.com/containmentzone/cyacrt/internal/api"
	"github.com/containmentzone/cyacrt/internal/conf"
)

// A supervisor reports its last state, answers on its socket while it
// runs, and takes the socket with it when it closes.
func TestSupervisor(t *testing.T) {
	var mu sync.Mutex
	var got []api.State
	r := &Runner{Dir: t.TempDir(), Report: func(kind, name string, st api.State) error {
		if kind != conf.KindBox || name != "a" {
			t.Errorf("report for %s %s", kind, name)
		}
		mu.Lock()
		got = append(got, st)
		mu.Unlock()
		return nil
	}}
	sup := r.supervise(conf.KindBox, "a")
	sup.set(api.Starting, "")
	if err := sup.serve(r.socket(conf.KindBox, "a")); err != nil {
		t.Fatal(err)
	}
	sup.op(api.OpReseeding)
	sup.running("runc")

	asked := map[string]api.State{}
	if err := r.Supervised(func(kind, name string, st api.State) { asked[kind+"/"+name] = st }); err != nil {
		t.Fatal(err)
	}
	if st := asked["cybox/a"]; st.Phase != api.Running || st.Runtime != "runc" || st.Since.IsZero() {
		t.Errorf("asked: %+v", asked)
	}

	sup.fail(errors.New("boom"))
	sup.set(api.Stopping, api.OpCleanup)
	sup.close()
	if last := got[len(got)-1]; last.Phase != api.Stopping || last.Op != api.OpCleanup || last.Error != "boom" || last.Runtime != "runc" {
		t.Errorf("last report %+v", last)
	}
	if _, err := os.Stat(r.socket(conf.KindBox, "a")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("socket left behind: %v", err)
	}
	asked = map[string]api.State{}
	r.Supervised(func(kind, name string, st api.State) { asked[kind+"/"+name] = st })
	if len(asked) != 0 {
		t.Errorf("a closed supervisor answered: %v", asked)
	}
}
