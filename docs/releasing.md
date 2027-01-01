# Building and releasing

With [Task](https://taskfile.dev). `task --list` shows all.

| Command | What it does | Sends anything out |
| --- | --- | --- |
| `task build` | `bin/sennit` for this machine | no |
| `task all` | A zip in `bin` for Linux and macOS, amd64 and arm64 each, with the licences of all that is in it | no, but for the time stamp of a signature |
| `task deb` | [Debian packages](debian.md) in `bin`, for amd64 and arm64. Needs no tool of Debian's. `REVISION=2` for another one of the same version | no |
| `task notarize-macos` | Has Apple check the signed macOS binaries | to Apple |
| `task container-local` | A container image for this machine | no |
| `task container` | Images for amd64 and arm64 | **pushes to Docker Hub** |
| `task homebrew-formula` | Writes `Formula/sennit.rb` in `../homebrew-tap`, to be committed and pushed there by hand | no |
| `task release-check` | Says what is missing for a release | no |
| `task release` | All of it: check, build, notarize, tag, image, GitHub release, formula | **yes** |

## Signing for macOS

Copy `.env.example` to `.env`, which isn't committed, and fill in the identity and the key for Apple's notary service. Without an identity the binaries get a signature that is good for the machine they were built on only. `task all` has to run on a Mac to sign.

Apple's ticket can't be attached to a program that isn't an app, so macOS asks Apple for it the first time it is run.

## A release

1. Raise `Version` in `internal/version`: the second number if anything changed in what is stored or sent, else the third.
2. Commit, and have `../homebrew-tap` up to date.
3. `task release`
4. Commit and push the formula in `../homebrew-tap`.

`REPO`, `REGISTRY`, `HUB` and `TAP` can be given in the same way if they are others than `paularlott/sennitfs`, `paularlott`, Docker Hub and `../homebrew-tap`. `BUILD_WITH` is `docker`, `podman` or `apple`.

Nothing is tagged or pushed before Apple has accepted the binaries.
