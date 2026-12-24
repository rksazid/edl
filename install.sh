#!/bin/sh
# Installs or updates bdl on macOS and Linux:
#   curl -fsSL https://raw.githubusercontent.com/rksazid/bdl/main/install.sh | sh
#
# Settings (environment variables):
#   BDL_INSTALL_DIR  where to put bdl   (default: ~/.local/bin)
#   BDL_VERSION      a tag like v0.1.0  (default: the latest release)
set -eu

fail() { echo "bdl install: $*" >&2; exit 1; }

# Everything is in a function, so a half-downloaded script does nothing.
main() {
  repo="https://github.com/rksazid/bdl"
  dir="${BDL_INSTALL_DIR:-$HOME/.local/bin}"

  case "$(uname -s)" in
    Darwin) os=darwin ;;
    Linux) os=linux ;;
    *) fail "only macOS and Linux are supported" ;;
  esac
  case "$(uname -m)" in
    arm64 | aarch64) arch=arm64 ;;
    x86_64 | amd64) arch=amd64 ;;
    *) fail "no build for $(uname -m)" ;;
  esac
  # An Intel shell on an Apple Silicon Mac reports x86_64.
  if [ "$os" = darwin ] && [ "$(sysctl -n sysctl.proc_translated 2>/dev/null || echo 0)" = 1 ]; then
    arch=arm64
  fi
  file="bdl-$os-$arch"

  if [ -n "${BDL_VERSION:-}" ]; then
    base="$repo/releases/download/$BDL_VERSION"
  else
    base="$repo/releases/latest/download"
  fi
  base="${BDL_BASE_URL:-$base}"

  if command -v curl >/dev/null 2>&1; then
    fetch() { curl -fsSL --retry 3 -o "$2" "$1"; }
  elif command -v wget >/dev/null 2>&1; then
    fetch() { wget -q -O "$2" "$1"; }
  else
    fail "curl or wget is needed"
  fi

  tmp="$(mktemp -d)"
  trap 'rm -rf "$tmp"' EXIT
  trap 'exit 1' INT TERM
  echo "Downloading $file..."
  fetch "$base/$file" "$tmp/$file" || fail "could not download $base/$file"
  fetch "$base/checksums.txt" "$tmp/checksums.txt" || fail "could not download the checksums"

  want="$(awk -v f="$file" '$2 == f { print $1 }' "$tmp/checksums.txt")"
  if command -v sha256sum >/dev/null 2>&1; then
    got="$(sha256sum "$tmp/$file" | cut -d ' ' -f 1)"
  else
    got="$(shasum -a 256 "$tmp/$file" | cut -d ' ' -f 1)"
  fi
  [ -n "$want" ] && [ "$want" = "$got" ] || fail "checksum mismatch, nothing was installed"

  mkdir -p "$dir"
  chmod 755 "$tmp/$file"
  # Copy next to the target, then rename: safe even while bdl is running.
  cp "$tmp/$file" "$dir/.bdl.new"
  mv -f "$dir/.bdl.new" "$dir/bdl"
  echo "Installed $("$dir/bdl" --version) to $dir/bdl"

  case ":$PATH:" in
    *":$dir:"*) echo "Run it with: bdl" ;;
    *)
      case "${SHELL:-}" in
        */zsh) rc="$HOME/.zshrc" ;;
        */bash) if [ "$os" = darwin ]; then rc="$HOME/.bash_profile"; else rc="$HOME/.bashrc"; fi ;;
        *) rc="$HOME/.profile" ;;
      esac
      echo
      echo "One more step: $dir is not on your PATH. Run this, then open a new terminal:"
      echo "  echo 'export PATH=\"$dir:\$PATH\"' >> $rc"
      ;;
  esac
}

main "$@"
