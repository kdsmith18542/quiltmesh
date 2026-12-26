**Early test version.** Quiltmesh runs open AI models on your own computer.
This alpha is for people who are happy to test early software and report
problems. Expect rough edges.

## New since alpha.9

- **Two new models.** Qwen3.5 9B suits ordinary PCs. Muse Glimmer 1.5 30B is
  for large graphics cards and is slow without one. Both think before they
  answer, so a reply can take a while.
- **Steadier downloads.** When a download stalls or crawls, Quiltmesh compares
  its sources and a new connection, and moves to a clearly faster one.
- **Two models retired.** Mistral Small 4 and gpt-oss 120B are no longer
  offered. If you have already downloaded one, you can keep using it.

Alpha.7 and newer update to this version from inside the app on Windows and
Linux. From alpha.6 or older, install it by hand. The app shows its version as
0.1.10.

If you use the AppImage, Quiltmesh may close after updating and not reopen. The
update is installed: open it again yourself.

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

- Running models together with other people is not available in this build.
  The share slider has no effect yet.
- Sharing your downloaded models waits until the PC has been idle for 5
  minutes, unless you choose "Always".
- Graphics-card support is new: tested on an NVIDIA GTX 1080 on Linux;
  Windows, AMD, Intel and Mac graphics are untested so far. Reports welcome.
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
