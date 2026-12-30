**Early test version.** Quiltmesh runs open AI models on your own computer.
This alpha is for people who are happy to test early software and report
problems. Expect rough edges.

## New since alpha.12

- **Three more models in Shared mode:** Muse Glimmer 1.5 30B, Qwen3.5 9B and
  Kimi Linear 48B A3B join Qwen3 8B, Qwen4 35B A3B and GLM-4.7-Flash. Shared
  chats can now use up to 8,192 tokens of context (up from 4,096), with up to
  1,024 tokens per reply.
- **Several chats at once per helper.** A helper that has room for more chats
  can keep serving another person instead of showing busy after one.
- **Faster first use on graphics cards for split models:** each stage prepares
  its graphics programs at start and keeps a program cache between stages.
- **Windows graphics-card donors** now use the card inside the confined stage
  sandbox, and clean Windows installs include the Visual C++ runtime for Local
  chat and sharing. (Found while testing fresh Windows 11 spots.)
- **Inkling 2 Mini** is in the model catalogue for Local chat. Shared mode does
  not serve it yet.

Alpha.7 and newer update to this version from inside the app on Windows and
Linux. From alpha.6 or older, install it by hand. The app shows its version as
0.1.13.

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

- Six models work in Shared mode: Qwen3 8B, Qwen4 35B A3B, GLM-4.7-Flash,
  Muse Glimmer 1.5 30B, Qwen3.5 9B and Kimi Linear 48B A3B. Shared mode keeps
  a request within 8,192 tokens of context and 1,024 tokens per reply.
- A Mac can use Shared mode but cannot help run models yet.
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
