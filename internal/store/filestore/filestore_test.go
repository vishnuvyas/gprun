package filestore

import (
	"testing"

	"gpurun/internal/store"
	"gpurun/internal/store/storetest"
)

func factory(t testing.TB, dir string) store.Store {
	t.Helper()
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestConformance(t *testing.T) { storetest.Run(t, factory) }

func TestCrashChild(t *testing.T) { storetest.CrashChild(t, factory) }

func TestCrashSafety(t *testing.T) { storetest.RunCrash(t, "TestCrashChild", factory, 2) }
