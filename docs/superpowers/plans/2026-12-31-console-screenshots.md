# Console Screenshots Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Save PNGs of the VM console after the boot command, periodically while waiting, and when a build fails, plus a command to capture any running VM.

**Architecture:** A new `console` package connects to a WebMKS WebSocket, decodes the framebuffer and returns an image; it knows nothing about Packer or govcd. `driver` turns a VM into a console target. Steps in `common` decide when to capture and where to write.

**Tech Stack:** Go 1.24, gorilla/websocket v1.5.3, Go `image` packages, packer-plugin-sdk v0.6.4.

**Spec:** `docs/superpowers/specs/2026-12-31-console-screenshots-design.md`

## Global Constraints

- `console_screenshot_dir` unset means no capture at all; `console_screenshot_interval` requires the directory.
- Files have mode 0600: `<vm>-after-boot-command.png`, `<vm>-waiting-005m.png`, `<vm>-failure.png`.
- Every capture is limited to 30 seconds, ticket request included. Failures are warnings: never set `state["error"]`, never return `ActionHalt`.
- No image data, MKS ticket or WebSocket URL in logs, UI output or errors.
- `console` imports only the standard library and gorilla/websocket. No new modules.
- Commits: author `Juan Font Alonso <juanfontalonso@gmail.com>`, no co-author lines. Work on branch `console-screenshots`; do not push or tag.
- Do not commit `.web-docs/components/builder/vcd-iso/` (untracked before this work).

## Review Focus

1. Build cancelled with Ctrl-C: the failure picture is still taken although the build context is cancelled (Task 4).
2. VCD hangs while issuing the ticket: cleanup continues after 30 seconds (Task 4).
3. The server closes, or stalls, halfway through a picture: a partial picture is returned, or an error if no pixels arrived (Task 1).
4. The screen changes resolution mid-capture (GRUB to installer): the picture has the new size and no stale pixels (Task 1).
5. Corrupt or absurd sizes from the server: an error, not a panic or a huge allocation (Task 1).

## Files

| File | Responsibility |
|---|---|
| `console/capture.go` | Target, dial, handshake, capture loop |
| `console/framebuffer.go` | Pixel storage, coverage, rectangle decoding |
| `console/capture_test.go` | Fake WebSocket console server and tests |
| `builder/vcd/driver/wmks.go`, `console.go` | Reader fix, redaction, `CaptureConsole` |
| `builder/vcd/driver/wmks_test.go` | Reader, Close and redaction tests |
| `builder/vcd/common/console_screenshot.go` | Config, saving files, the steps |
| `builder/vcd/common/console_screenshot_test.go` | Config and step tests |
| `builder/vcd/iso/config.go`, `builder.go` | Wiring |
| `cmd/vcdtest/main.go` | `screenshot` command |

---

### Task 1: Console capture package

**Files:** Create `console/capture.go`, `console/framebuffer.go`, `console/capture_test.go`

**Interfaces:**
- Produces:

```go
type Target struct {
	URL      string // wss URL including the ticket; never logged
	Origin   string
	Insecure bool
}

type Screenshot struct {
	Image    *image.RGBA
	Complete bool // every pixel was received
}

// Capture returns when the screen is fully covered or ctx ends.
func Capture(ctx context.Context, t Target) (*Screenshot, error)

var ErrNoPixels = errors.New("console sent no image data")
```

**Wire format (big-endian). Messages may span or share WebSocket frames, so read through an `io.Reader` over the frames.**

- Handshake: read 12-byte version and echo it; read count byte + types and send `1`; read 4-byte SecurityResult (0 = OK); send `1`; read 24-byte ServerInit (width u16, height u16, 16-byte pixel format, u32 name length) and the name.
- SetEncodings: `1, -260, -223, 1464686203, 1464686202, -23`. No SetPixelFormat. Then a non-incremental update request: `[3, 0, x, y, w, h]` with u16 coordinates.
- Message 0, update: padding u8, count u16, then rectangles of x, y, w, h u16 and encoding i32. Afterwards send the ACK `[127, 4, 0, 8, 1, 0, seq u16]` if ServerCaps had bit `0x20`, then an incremental request.
- Message 1: 1 padding byte, u16 first, u16 count, count*6 bytes; skip. Message 2: no body. Message 3: 3 padding bytes, u32 length, body; skip. Message 127: subtype u8, u16 total length including the 4-byte header, body. Subtype 0 is ServerCaps (u32).
- Encoding 0: w*h*4 bytes, stored blue, green, red, unused. Encoding 1: source x, y u16. Encoding -223: w, h are the new screen size; reset pixels and coverage, then send a full request.
- Encoding -260: control byte masked with `0xF0`. `0x80` is a fill: 3 bytes RGB. `0x90` is JPEG and `0xA0` is PNG, each preceded by a 1 to 3 byte compact length (7 bits, 7 bits, 8 bits, low bits first). Anything else is an error.

- [ ] **Step 1: Write the failing tests**

The fake server is an `httptest.NewTLSServer` that does the handshake for a 4x2 screen and then runs a per-test script. Tests:

| Test | Server sends | Assert |
|---|---|---|
| `TestCaptureFill` | fill (10,20,30) over 4x2 | all pixels `{10,20,30,255}`, `Complete` |
| `TestCaptureRawIsBGR` | raw 4x2, bytes `30,20,10,0` | pixels `{10,20,30,255}` |
| `TestCapturePNGAndJPEG` | PNG left half, JPEG right half | PNG exact, JPEG within 8 per channel, `Complete` |
| `TestCaptureCopyRect` | fill left 2x2, copy it to x=2 | right half equals left half |
| `TestCaptureSplitFrames` | the fill case, one byte per WebSocket frame | same result as the fill case |
| `TestCaptureOverlapIsNotComplete` | left half filled twice, then silence; ctx 200ms | no error, `Complete == false` |
| `TestCaptureAcks` | ServerCaps `0x20`, then 2 half fills | received ACK seq 0 before the incremental request |
| `TestCaptureServerClosesMidway` | half fill, then close | no error, `Complete == false` |
| `TestCaptureNoPixels` | handshake, then silence; ctx 200ms | `errors.Is(err, ErrNoPixels)`, returns within 1s |
| `TestCaptureResize` | fill 4x2, resize to 2x2 in the same update, fill 2x2 | bounds 2x2, only the new colour |
| `TestCaptureRejectsBadSizes` | subtests: rectangle outside the screen, 65535x65535 screen, PNG whose dimensions differ from its rectangle | error, no panic |
| `TestCaptureErrorHidesTicket` | HTTP 403 to the upgrade; URL path contains `cst-SECRET` | error does not contain `cst-SECRET` |

- [ ] **Step 2:** Run `go test -race -count 1 ./console/`. Expected: build failure, `Capture` undefined.
- [ ] **Step 3: Implement.** Decisions:
  - Coverage is one bool per pixel plus a remaining counter, so overlaps count once.
  - Limits: width and height 1 to 8192; encoded rectangle at most 32 MiB (`SetReadLimit` the same); check `image.DecodeConfig` against the rectangle before decoding.
  - Dial with `DialContext`; when ctx ends, close the connection to unblock reads. No per-read deadlines.
  - Finish an update message before checking completeness.
  - I/O error or ctx end after the handshake: return the partial picture if any pixel arrived, else wrap `ErrNoPixels`. Malformed data is always an error.
  - Dial errors say only "failed to connect to console" and the HTTP status or a cause with the URL removed.
- [ ] **Step 4:** Run `go test -race -count 1 ./console/`. Expected: PASS.
- [ ] **Step 5:** Commit `console` as "Add console screenshot capture package".

### Task 2: Fix the WMKS reader and stop leaking tickets

**Files:** Modify `builder/vcd/driver/wmks.go:219-333,588-600`. Create `builder/vcd/driver/wmks_test.go`.

**Interfaces:** Public signatures of `WMKSClient` do not change.

- [ ] **Step 1: Write the failing tests** against a TLS WebSocket server, with `MksTicket{Host: "127.0.0.1", Port: port, Ticket: "cst-SECRET"}`:
  - `TestReaderSurvivesQuietScreen`: after the handshake the server is silent for 700ms, then sends an empty update `[0,0,0,0]`; assert it receives an incremental update request within 2s.
  - `TestCloseUnblocksReader`: silent server; `Close()` returns within 1s, and a second `Close()` does not panic.
  - `TestConnectErrorHidesTicket`: server answers 403; error contains `403` and not `cst-SECRET`.
- [ ] **Step 2:** Run `go test -race -count 1 ./builder/vcd/driver/ -run 'Reader|Close|Connect'`. Expected: the quiet-screen and ticket tests FAIL.
- [ ] **Step 3: Implement.** Remove the read deadline, the `recover()` and the error counter: the reader logs the first read error (unless closing) and returns. `Close()` uses a `sync.Once`, closes `stopReader`, closes the connection, then waits for the reader and keepalive goroutines instead of sleeping. The keepalive also ends when the reader does. Remove the URL from both dial errors, naming only the host.
- [ ] **Step 4:** Run `go test -race -count 1 ./builder/vcd/driver/`. Expected: PASS.
- [ ] **Step 5:** Commit as "Fix WMKS reader dying on quiet screens and redact console ticket".

### Task 3: Capture a VM, and `vcdtest screenshot`

**Files:** Modify `builder/vcd/driver/console.go`, `cmd/vcdtest/main.go`, `CLAUDE.md` (Testing Tools). Test in `builder/vcd/driver/wmks_test.go`.

**Interfaces:**
- Consumes: `console.Capture`, `console.Target`, `console.Screenshot`.
- Produces:

```go
func (t *MksTicket) ConsoleTarget(insecure bool) console.Target
func CaptureConsole(ctx context.Context, client *govcd.VCDClient, vmHref string, insecure bool) (*console.Screenshot, error)

// in package console
func (s *Screenshot) WriteFile(path string) error
```

- [ ] **Step 1: Write the failing tests**
  - `TestConsoleTarget`: host `h`, port 443, ticket `cst-1` gives URL `wss://h:443/443;cst-1` with a slash before `cst-1` exactly as `WebSocketURL()` returns, and Origin `https://h`.
  - `TestWriteFile` (in `console`): writes over an existing 0644 file; result decodes as PNG with the same bounds, mode is 0600, and no other file remains in the directory.
- [ ] **Step 2:** Run `go test -race -count 1 ./console/ ./builder/vcd/driver/`. Expected: build failure.
- [ ] **Step 3: Implement.** `WriteFile` writes a temporary file (0600) in the same directory and renames it. `CaptureConsole` uses `AcquireMksTicketDirect`; govcd takes no context, so run it in a goroutine and select on `ctx.Done()`.
- [ ] **Step 4:** Add `screenshot [vm-href]` with flag `--output` (default `console.png`) and a 30s limit. It prints the path and size, adds a warning if incomplete, and exits 1 on error. Also stop `runConsoleTest` printing the ticket and WebSocket URL. Add the command to the list in `CLAUDE.md`.
- [ ] **Step 5:** Run `go test -race -count 1 ./console/ ./builder/vcd/driver/ && go run ./cmd/vcdtest screenshot --help`. Expected: PASS, and usage text with `--output`.
- [ ] **Step 6:** Commit as "Add vcdtest screenshot command".

### Task 4: Configuration and build steps

**Files:** Create `builder/vcd/common/console_screenshot.go` and its test. Modify `builder/vcd/iso/config.go`, `builder/vcd/iso/builder.go:228-253`, `docs/builders/vcd-iso.mdx` (include `ConsoleScreenshotConfig-not-required.mdx` next to line 113). Regenerate specs and partials.

**Interfaces:**
- Consumes: `driver.CaptureConsole`, `(*Screenshot).WriteFile`.
- Produces:

```go
type ConsoleScreenshotConfig struct {
	ConsoleScreenshotDir      string        `mapstructure:"console_screenshot_dir"`
	ConsoleScreenshotInterval time.Duration `mapstructure:"console_screenshot_interval"`
}
func (c *ConsoleScreenshotConfig) Prepare() []error

// Shared by the three steps below.
type ConsoleScreenshotter struct {
	Config  *ConsoleScreenshotConfig
	VMName  string
	Timeout time.Duration // 0 means 30s
	Capture func(ctx context.Context, state multistep.StateBag) (*console.Screenshot, error) // nil means the real one
}

type StepConsoleFailureScreenshot struct{ Shots *ConsoleScreenshotter }
type StepConsoleWatch struct{ Shots *ConsoleScreenshotter; HasBootCommand bool }
type StepConsoleWatchStop struct{ Watch *StepConsoleWatch }
```

- [ ] **Step 1: Write the failing tests** (fake `Capture`, `t.TempDir()`):
  - `TestScreenshotConfigPrepare`: empty is valid; interval without directory, and interval below `1m`, are errors (names have minute resolution); directory with `5m` is valid.
  - `TestDisabledNeverCaptures`: no directory; all three steps run and clean up with 0 captures.
  - `TestFailureScreenshotOnHalt` and `...OnCancel`: `vm-failure.png` exists. For cancel, the build context is already cancelled and the context `Capture` receives is not.
  - `TestNoFailureScreenshotOnSuccess`: 0 captures.
  - `TestCaptureErrorKeepsOriginalError`: `Capture` fails; `state["error"]` is unchanged, `Run` returns `ActionContinue`, the UI shows a warning.
  - `TestCaptureHangIsBounded`: `Capture` ignores its context, `Timeout` 50ms; Cleanup returns within 1s.
  - `TestWatch`: `HasBootCommand` true writes `vm-after-boot-command.png`, false does not. With `Interval` set directly to 20ms, captures repeat, and stop once `StepConsoleWatchStop.Run` or `StepConsoleWatch.Cleanup` returns.
  - `TestScreenshotName`: VM name `a/b` and 5 minutes elapsed gives `a_b-waiting-005m.png`.
- [ ] **Step 2:** Run `go test -race -count 1 ./builder/vcd/common/`. Expected: build failure.
- [ ] **Step 3: Implement.** Create the directory with 0700 if missing. Captures use `context.Background()` for failure pictures and the build context otherwise, each with the timeout. Announce failures as `Console at failure: <path>`; a partial picture adds "(incomplete)". Stopping the watch cancels its context and waits for the goroutine.
- [ ] **Step 4: Wire in.** Squash the config into `iso.Config` and call `Prepare()`. Step order: `StepRun`, `StepConsoleFailureScreenshot`, `StepBootCommand`, `StepConsoleWatch`, `StepWaitForIP`, `communicator.StepConnect`, `StepConsoleWatchStop`, `StepProvision`. Cleanups run in reverse, so the watch stops first, then the failure picture is taken, then `StepRun` powers off. Add `Insecure: true`, as `StepBootCommand` does today.
- [ ] **Step 5:** Run `make install-packer-sdc && go generate ./builder/vcd/common ./builder/vcd/iso`. Expected: both options appear in `builder/vcd/iso/config.hcl2spec.go`, and `git status` shows no unrelated generated changes.
- [ ] **Step 6:** Document both options, including that pictures may show secrets and that `-on-error=abort` takes no failure picture.
- [ ] **Step 7:** Run `make test && make build && make plugin-check`. Expected: all pass.
- [ ] **Step 8:** Commit as "Save console screenshots during builds".

### Task 5: Check against a real VCD

Creates and deletes a VM, so **ask the user before starting**. Use only VMs made for this test.

- [ ] **Step 1:** With `vcdtest screenshot`, capture a test VM at the boot menu, in text mode and in the installer. Open each PNG; text is readable and colours are right.
- [ ] **Step 2:** While `vcdtest console-test` types a long `--text`, take a screenshot. Record whether typing is interrupted; if it is, document that an open web console can be disconnected by periodic pictures.
- [ ] **Step 3:** Run the Debian example with `console_screenshot_dir`, a one-minute interval and a short `ssh_timeout` that forces a failure. Expected: all three kinds of file, the original SSH timeout as the error, and the VM deleted.
- [ ] **Step 4:** Repeat Step 1 on a Windows VM if one is available; otherwise report it as untested.
- [ ] **Step 5:** Search the `PACKER_LOG=1` output for `cst-`. Expected: no matches.
- [ ] **Step 6:** Delete the test VMs and confirm they are gone.
