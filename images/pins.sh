#!/bin/bash
# images/pins.sh -- the versions and digests of the executors a platform bundle
# carries. This file is the one place they are written down: images/platform.sh
# downloads the executors a bundle holds, checks them against these pins, and
# records the versions in the bundle's manifest. Nothing else pins them.
#
# The bundle is the operator's recipe, like the image's. Which programs go into
# it is not this repository's decision -- platform.sh takes the boxd it is given,
# and the executors below are the ones this project's own bundles carry. An
# operator who wants another set builds the archive themselves; docs/guest-image.md
# says what a bundle has to look like.
#
# shellcheck disable=SC2034  # every variable here is read by the script that sources the file
# Sourced with BOX_ARCH set (amd64 or arm64). It sets:
#   PRIME_AGENT_VERSION   the release tag of the executor's GitHub release
#   PRIME_AGENT_ARCH      its asset's architecture name (x64 or arm64)
#   PRIME_AGENT_SHA256    the sha256 of that release's linux tarball
#   OPENCODE_VERSION      the npm version
#   OPENCODE_NPM_PKG      the npm package that carries the binary for the arch
#                         (the launcher package installs it from npm's postinstall
#                         script, which needs the target CPU; the per-arch package
#                         is the same binary without that step)
#   OPENCODE_INTEGRITY    the npm integrity (sha512, base64) of that package
#   CLAUDE_ACP_VERSION    the npm version of @agentclientprotocol/claude-agent-acp
#   CLAUDE_ACP_PKGS       its whole npm tree for this architecture: one line per
#                         package, "name version integrity" (see below)
#
# The pins were re-checked against their public upstreams when this recipe came
# back (2026-11-04): prime-agent 0.10.2 is the tarball both of its linux releases
# describe, opencode 2.2.5 is the integrity the registry publishes for both of
# its linux packages, and claude-agent-acp 0.113.0's tree is what its own
# package.json resolves to (checked 2026-11-29). Changing a version means
# changing its pin: a download that does not match stops the build.
set -euo pipefail

PRIME_AGENT_VERSION=0.10.2
OPENCODE_VERSION=2.2.5
CLAUDE_ACP_VERSION=0.113.0

# CLAUDE_ACP_PKGS is the adapter and every package its dependencies resolve to,
# written out instead of installed: npm would run postinstall scripts and pick
# the packages of the host's CPU, and a bundle for another architecture has to
# build on this one. The per-architecture package (@anthropic-ai/
# claude-agent-sdk-linux-<arch>, the Claude Code binary the SDK starts) is the
# one entry that differs between architectures, so it is added per arch below.
#
# The versions are the exact ones @agentclientprotocol/claude-agent-acp 0.113.0
# depends on (its package.json pins every one of them; zod and diff are those
# pins, @agentclientprotocol/sdk and @anthropic-ai/claude-agent-sdk carry no
# further dependencies of their own). Nothing else is needed: the sdk's other
# platform packages are optional dependencies for other systems.
CLAUDE_ACP_PKGS="
@agentclientprotocol/claude-agent-acp 0.113.0 sha512-fXX8ulGhIg8qHNsy8iQgPV1ZtISwUSqIAmc0/CN2CgiAeMP1wOn0xbzwwOIKLXqoiNoOkvreT2dqvMhwSFKClw==
zod 4.6.7 sha512-g8W2D2kU6a8untc053fX1uVBKzM7yqAxW/3zwk83+6RyF2+SKOuV+c0wBDhUwzV1PaGapmZH+rmcUzPf+3CGwg==
diff 9.0.0 sha512-svtcdpS8CgJyqAjEQIXdb3OjhFVVYjzGAPO8WGCmRbrml64SPw/jJD4GoE98aR7r25A0XcgrK3F02yw9R/vhQw==
@agentclientprotocol/sdk 2.12.0 sha512-nSkamfY4Lw9/AVBU5G5V9p82ScXhANDMBybQwcPH/9+euUtZm04/VFUMaLj4gLFEXxQEy+QP1VQiKgSRbYVIPg==
@anthropic-ai/claude-agent-sdk 0.3.331 sha512-ml/MPqgO95tG5zcApBFxEyoDk57d9htP09R8AtPbKPUCHpsobf84IjkN4zhGvQgk8zsA9dXoeMGrQcCc8gQE/w==
"

case ${BOX_ARCH:-} in
  amd64)
    PRIME_AGENT_ARCH=x64
    PRIME_AGENT_SHA256=09659961dfde201cc39f1e69b607385d708da3e591f267a4fea04970afb8b005
    OPENCODE_NPM_PKG=@opencode/cli-linux-x64
    OPENCODE_INTEGRITY=sha512-BkHAfTqNsg/qphyHNrnH+DGkOxZsGjamNpM5DvwoEvz7ZAPNw8mEbMXGTCDOAH+/+40Eqeie6KNZBZZQwPCjaA==
    CLAUDE_ACP_PKGS+="@anthropic-ai/claude-agent-sdk-linux-x64 0.3.331 sha512-nfHSiLJdkpsVAFsXTriyW3r64gS1sp5zxvaoF2dmNqKixR4rf9ISDDi81gF9L1uk/bAEcBGRx34U6Itw+NYIEg==
"
    ;;
  arm64)
    PRIME_AGENT_ARCH=arm64
    PRIME_AGENT_SHA256=cd31de3a52dac3bdee44b723f10341cc5255f135acbcde8894575e324fa852b7
    OPENCODE_NPM_PKG=@opencode/cli-linux-arm64
    OPENCODE_INTEGRITY=sha512-O4qOy/WRYQmhClMB/5qBaoYfzaDK1+PJRQOfU80ixyj5ruQbCxraH+VW2UyHb6RWOlUv41fec+isd62LvCuwuA==
    CLAUDE_ACP_PKGS+="@anthropic-ai/claude-agent-sdk-linux-arm64 0.3.331 sha512-xiRxBxoM8Qa5fnjCFk5iFheL5GUroLuHPJ7UnD4v2Sv1tWxGoSL67AYnMZ6OdjMguZK09X4WlgOn1nL1m6NEOA==
"
    ;;
  *)
    printf 'pins.sh: BOX_ARCH must be amd64 or arm64 (got "%s")\n' "${BOX_ARCH:-}" >&2
    exit 1
    ;;
esac
