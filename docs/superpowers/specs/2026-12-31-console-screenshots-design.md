# Console screenshots: design

Status: approved 2026-12-31

## Why

Image builds take long and fail with random timeouts. Example: Ubuntu 26.04
builds that finish the boot command, get an IP, then wait 60 minutes while SSH
rejects the login. By the time anyone looks, Packer has deleted the VM. A
picture of the console at that moment is the missing evidence.

## Goals

- Save a PNG of the console when a build fails, before the VM is powered off.
- Save a PNG after the boot command and, optionally, every N minutes while
  waiting.
- Take a picture of any running VM by hand.
- Capture code with no Packer dependency, so `fleeting-plugin-vcd` can reuse it.

## Non-goals

Live browser view, VNC proxy, mouse/keyboard interaction, video.

## Must not happen

- A screenshot problem hides the original error, or blocks or fails a build or
  its cleanup.
- Image data or MKS tickets appear in logs or error messages.
- Pictures are taken without the user opting in.

## Configuration

| Option | Default | Meaning |
|---|---|---|
| `console_screenshot_dir` | unset (off) | Directory for the PNGs |
| `console_screenshot_interval` | unset (off) | Period between pictures while waiting; requires the directory |

Files are written with mode 0600:
`<vm>-after-boot-command.png`, `<vm>-waiting-005m.png`, `<vm>-failure.png`.

## Behaviour

- **Failure:** a step placed directly after `StepRun` takes the picture in its
  `Cleanup` when the build halted or was cancelled. Cleanups run in reverse
  order, so this happens before `StepRun` powers the VM off. It uses a fresh
  context (the build's may be cancelled) limited to 30 seconds. Errors are
  warnings.
- **After the boot command / periodic:** taken once `StepBootCommand` has closed
  its connection. Periodic pictures stop when the communicator connects or the
  build ends.
- **Connections:** each picture opens its own short console connection.
- **By hand:** `vcdtest screenshot <vm-href>`.

With `-on-error=abort` Packer skips cleanup, so there is no failure picture; the
VM is left running and `vcdtest screenshot` works on it.

## Capture

Based on measurements against our VCD by the packer-templates-vcd session:

- Normal RFB handshake, no SetPixelFormat.
- SetEncodings: 1, -260 (TightPNG), -223 (DesktopSize), 1464686203
  (ServerPush2), 1464686202 (ServerCaps), -23. Not FrameStamp.
- After each update, send the VMware ACK and an incremental update request.
- Decode raw, CopyRect, TightPNG (fill, JPEG, PNG) and DesktopSize.
- Rectangles overlap, so completeness is per-pixel coverage, not summed area.
  At the time limit, save a partial picture with a warning; save nothing if no
  pixels arrived.

## Related fixes

- `wmks.go` reader: remove the 500 ms read deadline. gorilla/websocket read
  errors are permanent, so the first quiet 500 ms kills the reader. `Close()`
  closes the connection to unblock it.
- `wmks.go` connection errors include the WebSocket URL and its ticket: redact.

## Approaches considered

- **A. Automatic snapshots (chosen):** works unattended and in CI, leaves
  evidence. Cannot interact with the VM.
- **B. Live browser view:** only helps if someone is watching.
- **C. VNC proxy:** most work, leaves nothing behind.

For capture, VCD's `screen:thumbnail` was measured and rejected: 64x48 pixels,
sometimes empty.

## Verify before calling it done

Not yet tested: Windows, the installer screen, text-mode/GRUB resolutions, and
whether a second console connection drops the first. Use only VMs created for
the test and delete them afterwards.

## Left to the builder

Package layout, internal APIs, and test structure. Decoder tests should run
against a local fake WebSocket server, without VCD.
