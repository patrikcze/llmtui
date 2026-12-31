package filelock

import (
	"bufio"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestMain(m *testing.M) {
	if path := os.Getenv("FILELOCK_TEST_HOLD"); path != "" {
		if _, err := Acquire(path, time.Second); err != nil {
			os.Exit(1)
		}
		_, _ = os.Stdout.WriteString("held\n")
		_, _ = os.Stdin.Read(make([]byte, 1)) // until the parent closes stdin
		os.Exit(0)                            // exits without releasing
	}
	os.Exit(m.Run())
}

func TestAcquireExcludesOtherHolders(t *testing.T) {
	path := filepath.Join(t.TempDir(), "data")
	var holders, acquired atomic.Int32
	var wg sync.WaitGroup
	for range 16 {
		wg.Go(func() {
			release, err := Acquire(path, 10*time.Second)
			if err != nil {
				t.Error(err)
				return
			}
			defer release()
			if holders.Add(1) != 1 {
				t.Error("two holders at once")
			}
			acquired.Add(1)
			time.Sleep(time.Millisecond) // give another holder time to show up
			holders.Add(-1)
		})
	}
	wg.Wait()
	if acquired.Load() != 16 {
		t.Fatalf("%d acquisitions, want 16", acquired.Load())
	}
}

func TestAcquireTimesOutWhileAnotherProcessHoldsAndRecoversAfterItsExit(t *testing.T) {
	path := filepath.Join(t.TempDir(), "data")
	holder := exec.Command(os.Args[0])
	holder.Env = append(os.Environ(), "FILELOCK_TEST_HOLD="+path)
	stdin, err := holder.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := holder.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := holder.Start(); err != nil {
		t.Fatal(err)
	}
	if line, err := bufio.NewReader(stdout).ReadString('\n'); err != nil || line != "held\n" {
		t.Fatalf("holder said %q, %v", line, err)
	}
	if _, err := Acquire(path, 20*time.Millisecond); !errors.Is(err, ErrTimeout) {
		t.Errorf("Acquire while held = %v, want ErrTimeout", err)
	}
	_ = stdin.Close()
	if err := holder.Wait(); err != nil {
		t.Fatal(err)
	}
	release, err := Acquire(path, time.Second)
	if err != nil {
		t.Fatalf("the lock outlived its process: %v", err)
	}
	release()
}

func TestAcquireNeedsAnExistingDirectory(t *testing.T) {
	if _, err := Acquire(filepath.Join(t.TempDir(), "missing", "data"), time.Second); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("err = %v, want ErrNotExist", err)
	}
}
