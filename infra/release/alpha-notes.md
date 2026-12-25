**Early test version.** Quiltmesh runs open AI models on your own computer.
This alpha is for people who are happy to test early software and report
problems. Expect rough edges.

## New since alpha.4

- **The app recovers by itself.** If its background service stops or crashes,
  Quiltmesh starts it again and reconnects. It also starts cleanly after a
  crash or power cut.
- **The window no longer freezes** while Quiltmesh starts or while an approval
  dialog is open.
- **Free embeddings in Shared mode.** With Shared mode on, you can turn text
  into embeddings on a project server without downloading the model. The server
  can read the text you send, so don't use it for anything private. It is a
  trial and may be offline at times.
- Shared mode connections check who is answering before they send your text.
- Shared chat is no longer offered for models that nobody can serve yet.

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

## Limits of this alpha

- Shared mode (running models together with other people) is still
  experimental. It stays off unless you turn it on in Settings.
- Graphics-card support is new: tested on an NVIDIA GTX 1080 on Linux;
  Windows, AMD, Intel and Mac graphics are untested so far. Reports welcome.
- No automatic updates. Install the next version by hand.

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
