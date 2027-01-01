# Building and releasing

Building needs Go 1.27.5 or later. Without anything else, `go build -o bin/sennit ./cmd/sennit` builds the program for this machine. Everything below uses [Task](https://taskfile.dev). `task --list` shows all commands.

| Command | What it does | Sends anything out |
| --- | --- | --- |
| `task build` | Builds `bin/sennit` for this machine | no |
| `task all` | Builds a zip in `bin` for Linux and macOS, amd64 and arm64 each, with the licences of everything in it | no, except for the time stamp of a signature |
| `task deb` | Builds [Debian packages](debian.md) in `bin`, for amd64 and arm64. Needs none of Debian's tools. Use `REVISION=2` for another package of the same version | no |
| `task notarize-macos` | Has Apple check the signed macOS binaries | to Apple |
| `task container-local` | Builds a container image for this machine | no |
| `task container` | Builds images for amd64 and arm64 | **pushes to Docker Hub** |
| `task homebrew-formula` | Writes `Formula/sennit.rb` in `../homebrew-tap`, for you to commit and push there by hand. It refuses zips of another version | no |
| `task release-check` | Says what is missing for a release | no |
| `task release` | Does all of it: check, build, notarize, tag, image, GitHub release, formula | **yes** |

## Signing for macOS

Copy `.env.example` to `.env`, which isn't committed, and fill in the identity and the key for Apple's notary service. Without an identity, the binaries get a signature that is only valid on the machine they were built on. To sign, you must run `task all` on a Mac. `task release` doesn't start without the identity and the key.

Apple's ticket can't be attached to a program that isn't an app, so macOS asks Apple for it the first time the program is run. macOS blocks a signed program that Apple hasn't checked if it was downloaded with a browser, but not if Homebrew installed it.

## A release

1. Raise `Version` in `internal/version`: the second number if anything changed in what is stored or sent, otherwise the third.
2. Commit, and make sure `../homebrew-tap` is up to date.
3. Run `task release`.
4. Commit and push the formula in `../homebrew-tap`.

You can set `REPO`, `REGISTRY`, `HUB` and `TAP` in the same way if yours differ from `paularlott/sennitfs`, `paularlott`, Docker Hub and `../homebrew-tap`. `BUILD_WITH` is `docker`, `podman` or `apple`.

Nothing is tagged or pushed before the container image has been built and Apple has accepted the binaries.
