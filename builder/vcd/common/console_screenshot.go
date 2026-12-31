//go:generate packer-sdc struct-markdown
//go:generate packer-sdc mapstructure-to-hcl2 -type ConsoleScreenshotConfig

package common

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/hashicorp/packer-plugin-sdk/multistep"
	packersdk "github.com/hashicorp/packer-plugin-sdk/packer"
	"github.com/juanfont/packer-plugin-vcd/builder/vcd/driver"
	"github.com/juanfont/packer-plugin-vcd/console"
)

// ConsoleScreenshotConfig controls saving pictures of the VM console during a
// build, to see what the VM was doing when a build stalls or fails.
type ConsoleScreenshotConfig struct {
	// Directory where PNG pictures of the VM console are saved: one after the
	// boot command, and one if the build fails, before the VM is powered off.
	// It is created if needed. Pictures from an earlier build with the same VM
	// name are overwritten, but not deleted. Unset by default, which disables
	// console pictures.
	//
	// ~> **Note:** The console can show passwords and tokens. Treat the
	// pictures as secrets, especially if you store them as CI artifacts.
	//
	// ~> **Note:** VCD allows one console session per VM. While you have the VM's
	// web console open, pictures fail with a warning about an invalid state.
	//
	// ~> **Note:** The picture of the failure is part of Packer's cleanup, so
	// there is none with `-on-error=abort` or
	// `-on-error=run-cleanup-provisioner`, or if you choose to abort when
	// Packer asks.
	ConsoleScreenshotDir string `mapstructure:"console_screenshot_dir"`

	// Also save a picture at this interval while waiting for the VM to become
	// reachable, such as `5m`. The minimum is `1m`. Requires
	// `console_screenshot_dir`. Unset by default.
	ConsoleScreenshotInterval time.Duration `mapstructure:"console_screenshot_interval"`
}

func (c *ConsoleScreenshotConfig) Prepare() []error {
	if c.ConsoleScreenshotInterval == 0 {
		return nil
	}
	var errs []error
	if c.ConsoleScreenshotDir == "" {
		errs = append(errs, errors.New("'console_screenshot_interval' requires 'console_screenshot_dir'"))
	}
	if c.ConsoleScreenshotInterval < time.Minute {
		errs = append(errs, errors.New("'console_screenshot_interval' must be at least 1m"))
	}
	return errs
}

const (
	consoleScreenshotTimeout = 30 * time.Second

	// How long a capture may take to hand over a partial picture once its time
	// is up.
	consoleScreenshotGrace = 500 * time.Millisecond

	stateConsoleVMHref = "console_vm_href"
)

// ConsoleScreenshotter takes console pictures for the steps below. Pictures
// are best effort: a problem is only ever a warning.
type ConsoleScreenshotter struct {
	Config   *ConsoleScreenshotConfig
	VMName   string
	Insecure bool          // accept invalid TLS certificates
	Timeout  time.Duration // per picture, 30s if 0

	// Capture replaces the real capture in tests.
	Capture func(ctx context.Context, state multistep.StateBag) (*console.Screenshot, error)
}

func (s *ConsoleScreenshotter) enabled() bool { return s.Config.ConsoleScreenshotDir != "" }

func (s *ConsoleScreenshotter) path(label string) string {
	name := strings.NewReplacer("/", "_", `\`, "_").Replace(s.VMName)
	return filepath.Join(s.Config.ConsoleScreenshotDir, name+"-"+label+".png")
}

func waitingLabel(elapsed time.Duration) string {
	return fmt.Sprintf("waiting-%03dm", int(elapsed.Round(time.Minute).Minutes()))
}

// take saves one picture and announces it as "<title>: <path>".
func (s *ConsoleScreenshotter) take(ctx context.Context, state multistep.StateBag, title, label string) {
	ui := state.Get("ui").(packersdk.Ui)
	shot, err := s.capture(ctx, state)
	if ctx.Err() != nil {
		return // the build moved on or was cancelled
	}
	path := s.path(label)
	if err == nil {
		err = os.MkdirAll(s.Config.ConsoleScreenshotDir, 0o700)
	}
	if err == nil {
		err = shot.WriteFile(path)
	}
	if err != nil {
		ui.Sayf("Warning: could not save a picture of the console: %s", err)
		return
	}
	if !shot.Complete {
		path += " (incomplete)"
	}
	ui.Sayf("%s: %s", title, path)
}

func (s *ConsoleScreenshotter) capture(ctx context.Context, state multistep.StateBag) (*console.Screenshot, error) {
	timeout := s.Timeout
	if timeout == 0 {
		timeout = consoleScreenshotTimeout
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	capture := s.Capture
	if capture == nil {
		capture = s.captureVM
	}
	type result struct {
		shot *console.Screenshot
		err  error
	}
	done := make(chan result, 1)
	go func() {
		shot, err := capture(ctx, state)
		done <- result{shot, err}
	}()

	select {
	case r := <-done:
		return r.shot, r.err
	case <-ctx.Done():
	}
	select {
	case r := <-done:
		return r.shot, r.err
	case <-time.After(consoleScreenshotGrace):
		return nil, ctx.Err()
	}
}

func (s *ConsoleScreenshotter) captureVM(ctx context.Context, state multistep.StateBag) (*console.Screenshot, error) {
	href, ok := state.Get(stateConsoleVMHref).(string)
	if !ok || href == "" {
		return nil, errors.New("the VM has no address in VCD")
	}
	client := state.Get("driver").(driver.Driver).GetClient()
	return driver.CaptureConsole(ctx, client, href, s.Insecure)
}

// StepConsoleFailureScreenshot takes a picture in its cleanup if the build
// failed. It must come right after StepRun: cleanups run in reverse order, so
// the VM is then still running.
type StepConsoleFailureScreenshot struct{ Shots *ConsoleScreenshotter }

func (s *StepConsoleFailureScreenshot) Run(_ context.Context, state multistep.StateBag) multistep.StepAction {
	// Remember where the VM is. Later steps refresh the VM object, which is
	// not safe to read from the goroutine taking the periodic pictures.
	if vm, ok := state.Get("vm").(driver.VirtualMachine); ok && s.Shots.enabled() {
		state.Put(stateConsoleVMHref, vm.GetVM().VM.HREF)
	}
	return multistep.ActionContinue
}

func (s *StepConsoleFailureScreenshot) Cleanup(state multistep.StateBag) {
	_, cancelled := state.GetOk(multistep.StateCancelled)
	_, halted := state.GetOk(multistep.StateHalted)
	if !s.Shots.enabled() || (!cancelled && !halted) {
		return
	}
	// Not the build's context, which is already done if it was cancelled.
	s.Shots.take(context.Background(), state, "Console at failure", "failure")
}

// StepConsoleWatch takes a picture once the boot command has been typed, and
// then one at every interval until StepConsoleWatchStop runs or the build ends.
type StepConsoleWatch struct {
	Shots          *ConsoleScreenshotter
	HasBootCommand bool

	cancel context.CancelFunc
	done   chan struct{}
}

func (s *StepConsoleWatch) Run(ctx context.Context, state multistep.StateBag) multistep.StepAction {
	if !s.Shots.enabled() {
		return multistep.ActionContinue
	}
	if s.HasBootCommand {
		s.Shots.take(ctx, state, "Console after boot command", "after-boot-command")
	}
	interval := s.Shots.Config.ConsoleScreenshotInterval
	if interval <= 0 {
		return multistep.ActionContinue
	}

	ctx, s.cancel = context.WithCancel(ctx)
	s.done = make(chan struct{})
	go func() {
		defer close(s.done)
		start := time.Now()
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				s.Shots.take(ctx, state, "Console while waiting", waitingLabel(time.Since(start)))
			}
		}
	}()
	return multistep.ActionContinue
}

func (s *StepConsoleWatch) stop() {
	if s.cancel != nil {
		s.cancel()
		<-s.done
	}
}

func (s *StepConsoleWatch) Cleanup(multistep.StateBag) { s.stop() }

// StepConsoleWatchStop ends the periodic pictures. It comes after the
// communicator has connected.
type StepConsoleWatchStop struct{ Watch *StepConsoleWatch }

func (s *StepConsoleWatchStop) Run(context.Context, multistep.StateBag) multistep.StepAction {
	s.Watch.stop()
	return multistep.ActionContinue
}

func (s *StepConsoleWatchStop) Cleanup(multistep.StateBag) {}
