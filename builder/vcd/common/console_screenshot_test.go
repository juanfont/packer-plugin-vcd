package common

import (
	"bytes"
	"context"
	"errors"
	"image"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hashicorp/packer-plugin-sdk/multistep"
	packersdk "github.com/hashicorp/packer-plugin-sdk/packer"
	"github.com/juanfont/packer-plugin-vcd/console"
)

type shotsTest struct {
	shots *ConsoleScreenshotter
	state multistep.StateBag
	out   *bytes.Buffer
	count atomic.Int32
	dir   string
}

func newShotsTest(t *testing.T) *shotsTest {
	t.Helper()
	st := &shotsTest{out: new(bytes.Buffer), dir: filepath.Join(t.TempDir(), "console")}
	st.state = new(multistep.BasicStateBag)
	st.state.Put("ui", &packersdk.BasicUi{Reader: new(bytes.Buffer), Writer: st.out, ErrorWriter: st.out})
	st.shots = &ConsoleScreenshotter{
		Config: &ConsoleScreenshotConfig{ConsoleScreenshotDir: st.dir},
		VMName: "vm",
		Capture: func(context.Context, multistep.StateBag) (*console.Screenshot, error) {
			st.count.Add(1)
			return &console.Screenshot{Image: image.NewRGBA(image.Rect(0, 0, 2, 2)), Complete: true}, nil
		},
	}
	return st
}

func (st *shotsTest) wantFiles(t *testing.T, want ...string) {
	t.Helper()
	entries, _ := os.ReadDir(st.dir)
	var got []string
	for _, e := range entries {
		got = append(got, e.Name())
	}
	if strings.Join(got, " ") != strings.Join(want, " ") {
		t.Fatalf("files = %v, want %v", got, want)
	}
}

func TestScreenshotConfigPrepare(t *testing.T) {
	tests := []struct {
		name  string
		cfg   ConsoleScreenshotConfig
		valid bool
	}{
		{"unset", ConsoleScreenshotConfig{}, true},
		{"directory only", ConsoleScreenshotConfig{ConsoleScreenshotDir: "d"}, true},
		{"directory and interval", ConsoleScreenshotConfig{"d", 5 * time.Minute}, true},
		{"interval without directory", ConsoleScreenshotConfig{"", 5 * time.Minute}, false},
		{"interval under a minute", ConsoleScreenshotConfig{"d", 59 * time.Second}, false},
		{"negative interval", ConsoleScreenshotConfig{"d", -time.Minute}, false},
	}
	for _, tt := range tests {
		if errs := tt.cfg.Prepare(); (len(errs) == 0) != tt.valid {
			t.Errorf("%s: errors = %v, want valid = %v", tt.name, errs, tt.valid)
		}
	}
}

func TestDisabledNeverCaptures(t *testing.T) {
	st := newShotsTest(t)
	st.shots.Config = &ConsoleScreenshotConfig{}
	watch := &StepConsoleWatch{Shots: st.shots, HasBootCommand: true}
	steps := []multistep.Step{&StepConsoleFailureScreenshot{Shots: st.shots}, watch, &StepConsoleWatchStop{Watch: watch}}
	for _, s := range steps {
		if got := s.Run(context.Background(), st.state); got != multistep.ActionContinue {
			t.Fatalf("Run = %v", got)
		}
	}
	st.state.Put(multistep.StateHalted, true)
	for i := len(steps) - 1; i >= 0; i-- {
		steps[i].Cleanup(st.state)
	}
	if n := st.count.Load(); n != 0 {
		t.Fatalf("captures = %d", n)
	}
}

func TestFailureScreenshotOnHalt(t *testing.T) {
	st := newShotsTest(t)
	st.state.Put(multistep.StateHalted, true)
	(&StepConsoleFailureScreenshot{Shots: st.shots}).Cleanup(st.state)
	st.wantFiles(t, "vm-failure.png")
	if want := "Console at failure: " + filepath.Join(st.dir, "vm-failure.png"); !strings.Contains(st.out.String(), want) {
		t.Fatalf("output = %q, want %q", st.out, want)
	}
}

func TestFailureScreenshotOnCancel(t *testing.T) {
	st := newShotsTest(t)
	inner := st.shots.Capture
	st.shots.Capture = func(ctx context.Context, state multistep.StateBag) (*console.Screenshot, error) {
		if err := ctx.Err(); err != nil {
			t.Errorf("capture context is already done: %v", err)
		}
		return inner(ctx, state)
	}
	ctx, cancel := context.WithCancel(context.Background())
	step := &StepConsoleFailureScreenshot{Shots: st.shots}
	step.Run(ctx, st.state)
	cancel()
	st.state.Put(multistep.StateCancelled, true)
	step.Cleanup(st.state)
	st.wantFiles(t, "vm-failure.png")
}

func TestNoFailureScreenshotOnSuccess(t *testing.T) {
	st := newShotsTest(t)
	step := &StepConsoleFailureScreenshot{Shots: st.shots}
	step.Run(context.Background(), st.state)
	step.Cleanup(st.state)
	if n := st.count.Load(); n != 0 {
		t.Fatalf("captures = %d", n)
	}
}

func TestCaptureErrorKeepsOriginalError(t *testing.T) {
	st := newShotsTest(t)
	original := errors.New("timeout waiting for SSH")
	st.state.Put("error", original)
	st.state.Put(multistep.StateHalted, true)
	st.shots.Capture = func(context.Context, multistep.StateBag) (*console.Screenshot, error) {
		return nil, errors.New("no console")
	}
	watch := &StepConsoleWatch{Shots: st.shots, HasBootCommand: true}
	if got := watch.Run(context.Background(), st.state); got != multistep.ActionContinue {
		t.Fatalf("Run = %v", got)
	}
	watch.Cleanup(st.state)
	(&StepConsoleFailureScreenshot{Shots: st.shots}).Cleanup(st.state)
	if got := st.state.Get("error"); got != original {
		t.Fatalf("error = %v", got)
	}
	if n := strings.Count(st.out.String(), "Warning: "); n != 2 {
		t.Fatalf("output = %q, want 2 warnings", st.out)
	}
}

func TestCaptureHangIsBounded(t *testing.T) {
	st := newShotsTest(t)
	hang := make(chan struct{})
	defer close(hang)
	st.shots.Timeout = 50 * time.Millisecond
	st.shots.Capture = func(context.Context, multistep.StateBag) (*console.Screenshot, error) {
		<-hang
		return nil, errors.New("too late")
	}
	st.state.Put(multistep.StateHalted, true)
	start := time.Now()
	(&StepConsoleFailureScreenshot{Shots: st.shots}).Cleanup(st.state)
	if d := time.Since(start); d > time.Second {
		t.Fatalf("Cleanup took %s", d)
	}
}

// The real capture returns what it has once its context ends.
func TestPartialPictureAtTimeLimitIsKept(t *testing.T) {
	st := newShotsTest(t)
	st.shots.Timeout = 50 * time.Millisecond
	st.shots.Capture = func(ctx context.Context, _ multistep.StateBag) (*console.Screenshot, error) {
		<-ctx.Done()
		time.Sleep(20 * time.Millisecond)
		return &console.Screenshot{Image: image.NewRGBA(image.Rect(0, 0, 2, 2))}, nil
	}
	st.state.Put(multistep.StateHalted, true)
	(&StepConsoleFailureScreenshot{Shots: st.shots}).Cleanup(st.state)
	st.wantFiles(t, "vm-failure.png")
	if !strings.Contains(st.out.String(), "(incomplete)") {
		t.Fatalf("output = %q", st.out)
	}
}

func TestWatchAfterBootCommand(t *testing.T) {
	for _, has := range []bool{true, false} {
		st := newShotsTest(t)
		watch := &StepConsoleWatch{Shots: st.shots, HasBootCommand: has}
		watch.Run(context.Background(), st.state)
		watch.Cleanup(st.state)
		if has {
			st.wantFiles(t, "vm-after-boot-command.png")
		} else {
			st.wantFiles(t)
		}
	}
}

func TestWatchRepeatsUntilStopped(t *testing.T) {
	for name, stop := range map[string]func(*StepConsoleWatch, multistep.StateBag){
		"stop step": func(w *StepConsoleWatch, s multistep.StateBag) {
			(&StepConsoleWatchStop{Watch: w}).Run(context.Background(), s)
		},
		"cleanup": func(w *StepConsoleWatch, s multistep.StateBag) { w.Cleanup(s) },
	} {
		t.Run(name, func(t *testing.T) {
			st := newShotsTest(t)
			st.shots.Config.ConsoleScreenshotInterval = 20 * time.Millisecond
			watch := &StepConsoleWatch{Shots: st.shots}
			watch.Run(context.Background(), st.state)
			for deadline := time.Now().Add(5 * time.Second); st.count.Load() < 3; {
				if time.Now().After(deadline) {
					t.Fatal("captures did not repeat")
				}
				time.Sleep(5 * time.Millisecond)
			}
			stop(watch, st.state)
			n := st.count.Load()
			time.Sleep(100 * time.Millisecond)
			if got := st.count.Load(); got != n {
				t.Fatalf("captures went from %d to %d after stopping", n, got)
			}
			watch.Cleanup(st.state) // always runs as well
		})
	}
}

func TestScreenshotName(t *testing.T) {
	s := &ConsoleScreenshotter{Config: &ConsoleScreenshotConfig{ConsoleScreenshotDir: "d"}, VMName: "a/b"}
	if got, want := s.path(waitingLabel(5*time.Minute+time.Second)), filepath.Join("d", "a_b-waiting-005m.png"); got != want {
		t.Fatalf("path = %q, want %q", got, want)
	}
}
