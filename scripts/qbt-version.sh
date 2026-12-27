# The qBittorrent that vela runs with: a static qbittorrent-nox of
# https://github.com/userdocs/qbittorrent-nox-static, pinned by its checksum.
# deploy.sh reads this file, and qbt-test.sh, which runs the x86_64 build of
# the same release on the development machine.
#
# nCore allows stable versions only, from 5.2.2 on: no beta and no release
# candidate here. For a new version take the tag of the release, and the
# digests that GitHub shows next to the files aarch64-qbittorrent-nox and
# x86_64-qbittorrent-nox.
# shellcheck shell=sh disable=SC2034 # the scripts use the variables
QBT_VERSION=5.3.2
QBT_RELEASE=release-5.3.2_v2.1.3
QBT_SHA256_ARM64=d514703a8ffb6a66175a357cda8428861da5e01191b64383b751f50be550058d
QBT_SHA256_AMD64=e35bfa325f6a1fe7257b0b89208df31e523b87f46191df814f0a6f7bb5979513
