**Early test version.** Quiltmesh runs open AI models on your own computer.
This alpha is for people who are happy to test early software and report
problems. Expect rough edges.

## New since alpha.10

- **AppImage updates reopen again.** If you installed alpha.9 or alpha.10,
  updating from inside the app now starts the new version properly.
- **Replies use each model's recommended settings.** Local chats follow the
  sampling advice in the model catalogue, and thinking replies leave room for
  the answer instead of spending the whole limit on reasoning.
- **Long chats say what was left out.** When a conversation no longer fits,
  Quiltmesh keeps the newest messages and tells you that older ones were left
  out.
- **Graphics memory is freed between chats.** Local chat leaves more room on
  the card, unloads a model after 10 idle minutes, and runs search on the CPU.
- **Works on minimal Ubuntu installs.** The Linux packages now include the
  OpenMP library that the inference engine needs.

Alpha.7 and newer update to this version from inside the app on Windows and
Linux. From alpha.6 or older, install it by hand. The app shows its version as
0.1.11.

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
