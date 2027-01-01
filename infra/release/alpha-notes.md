**Early test version.** Quiltmesh runs open AI models on your own computer.
This alpha is for people who are happy to test early software and report
problems. Expect rough edges.

## New since alpha.15

- **Faster first word in Shared mode.** Quiltmesh connects to the helping PCs
  while you type, so sending doesn't wait for that. Only the chat's random name
  goes out before you press Send, not what you typed. The helping PCs need this
  version too.

Alpha.7 and newer update to this version from inside the app on Windows and
Linux. From alpha.6 or older, install it by hand. The app shows its version as
0.1.16.

## What works

- Browse the model catalogue and download a model. Downloads come from the
  project mirror, with the original host as a fallback, and every piece is
  checked before it is used.
- Chat with a model on your own computer (Local inference). Nothing you type
  leaves your computer.
- Big models start sooner: Quiltmesh downloads a small "draft" model first so
  you can start chatting, then switches to the full model on its own when it
  has finished downloading. Replies from the draft are labelled.
- Downloads continue after you close and reopen the app.
- Turn text into embeddings on your own computer, or on a project server with
  Shared mode on. The server can read the text you send it, so don't use it for
  anything private. It is a trial and may be offline at times.

## Limits of this alpha

- Seven models work in Shared mode: Qwen3 8B, Qwen4 35B A3B, GLM-4.7-Flash,
  Muse Glimmer 1.5 30B, Qwen3.5 9B, Kimi Linear 48B A3B and Inkling 2 Mini.
  Shared mode keeps a request within 8,192 tokens of context and 1,024 tokens
  per reply. Inkling 2 Mini's looped core is verified with a tiny synthetic
  looped model and production-shape planning; a full-size multi-PC split run
  has not been measured yet.
- A Mac can use Shared mode but cannot help run models yet.
- The Linux AppImage can use Shared mode but cannot help run models yet. Use
  the `.deb` to help.
- Sharing your downloaded models waits until the PC has been idle for 5
  minutes, unless you choose "Always".
- Graphics-card support is new: tested on NVIDIA cards; AMD, Intel and Mac
  graphics are untested so far. Reports welcome.
- Updating from inside the app is new and has had little testing. On a Mac,
  install new versions by hand.

## Installing

The installers are **not signed yet**, so your computer will warn you.

- **Windows** (64-bit): run the `-setup.exe` or `.msi`. If SmartScreen says
  "Windows protected your PC", choose **More info → Run anyway**.
- **macOS** (Apple Silicon only): open the `.dmg` and drag Quiltmesh to
  Applications. The first time, right-click the app and choose **Open**. If
  macOS says the app is damaged, run
  `xattr -dr com.apple.quarantine /Applications/Quiltmesh.app` in Terminal.
- **Linux** (x86-64, Ubuntu 22.04 or newer, or similar): use the `.deb`, or
  make the `.AppImage` executable and run it.

Check your download against `SHA256SUMS` if you like.

## Feedback

Open an issue at https://github.com/kdsmith18542/quiltmesh/issues. Issues are
public: don't include personal information.

The bundled inference engine is llama.cpp b13559 (MIT licence), unchanged
from its official release.
