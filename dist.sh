#!/usr/bin/env bash
# Build release binaries and linux packages (deb, rpm, pkg.tar.zst, AppImage) into dist/.
# Usage: ./dist.sh [version]
set -euo pipefail

ROOT=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)
cd "$ROOT"

VERSION=${1:-${VERSION:-dev}}
VERSION=${VERSION#v}
DIST="$ROOT/dist"
STAGE="$ROOT/build"

NFPM=${NFPM:-nfpm}
if ! command -v "$NFPM" >/dev/null 2>&1; then
  echo "dist: nfpm not found (go install github.com/goreleaser/nfpm/v2/cmd/nfpm@latest)" >&2
  exit 1
fi

APPIMAGETOOL=${APPIMAGETOOL:-appimagetool}
APPIMAGE_RUNTIME_DIR=${APPIMAGE_RUNTIME_DIR:-}
BUILD_APPIMAGE=0
if command -v "$APPIMAGETOOL" >/dev/null 2>&1 || [[ -x "$APPIMAGETOOL" ]]; then
  BUILD_APPIMAGE=1
elif [[ -n "${CI:-}" || -n "${REQUIRE_APPIMAGE:-}" ]]; then
  echo "dist: appimagetool not found (set APPIMAGETOOL or install appimagetool)" >&2
  exit 1
else
  echo "dist: appimagetool not found; skipping AppImage packaging" >&2
fi

rm -rf "$DIST" "$STAGE"
mkdir -p "$DIST" "$STAGE"

for target in linux/amd64 linux/arm64 darwin/amd64 darwin/arm64; do
  os=${target%/*}
  arch=${target#*/}
  asset="teleconvert_${os}_${arch}"

  mkdir -p "$STAGE/$asset"
  CGO_ENABLED=0 GOOS="$os" GOARCH="$arch" \
    go build -trimpath -ldflags="-s -w -X main.version=v${VERSION}" \
    -o "$STAGE/$asset/teleconvert" .
  tar -C "$STAGE/$asset" -czf "$DIST/${asset}.tar.gz" teleconvert

  [[ "$os" == linux ]] || continue
  sed -e "s|\${ARCH}|$arch|g" -e "s|\${VERSION}|$VERSION|g" \
    "$ROOT/nfpm.yaml" > "$STAGE/nfpm.yaml"
  for packager in deb rpm archlinux; do
    case "$packager" in
      deb) ext=deb ;;
      rpm) ext=rpm ;;
      archlinux) ext=pkg.tar.zst ;;
    esac
    "$NFPM" package --config "$STAGE/nfpm.yaml" --packager "$packager" \
      --target "$DIST/${asset}.${ext}"
  done

  if [[ "$BUILD_APPIMAGE" -eq 1 ]]; then
    case "$arch" in
      amd64) appimage_arch=x86_64 ;;
      arm64) appimage_arch=aarch64 ;;
      *)
        echo "dist: unsupported AppImage architecture: $arch" >&2
        exit 1
        ;;
    esac

    appdir="$STAGE/${asset}.AppDir"
    mkdir -p \
      "$appdir/usr/bin" \
      "$appdir/usr/share/teleconvert" \
      "$appdir/usr/share/applications" \
      "$appdir/usr/share/icons/hicolor/scalable/apps"

    install -m 0755 "$STAGE/$asset/teleconvert" "$appdir/usr/bin/teleconvert"
    install -m 0644 "$ROOT/example-config.yaml" "$appdir/usr/share/teleconvert/example-config.yaml"
    install -m 0644 "$ROOT/packaging/teleconvert.desktop" "$appdir/teleconvert.desktop"
    install -m 0644 "$ROOT/packaging/teleconvert.desktop" "$appdir/usr/share/applications/teleconvert.desktop"
    install -m 0644 "$ROOT/packaging/teleconvert.svg" "$appdir/teleconvert.svg"
    install -m 0644 "$ROOT/packaging/teleconvert.svg" "$appdir/usr/share/icons/hicolor/scalable/apps/teleconvert.svg"
    ln -sf teleconvert.svg "$appdir/.DirIcon"

    cat > "$appdir/AppRun" <<'EOF'
#!/bin/sh
HERE="${APPDIR:-$(CDPATH= cd -- "$(dirname -- "$0")" && pwd)}"
if [ -n "${OWD:-}" ]; then
  cd -- "$OWD" || exit 1
fi
exec "$HERE/usr/bin/teleconvert" "$@"
EOF
    chmod 0755 "$appdir/AppRun"

    appimagetool_args=(--no-appstream)
    if [[ -n "$APPIMAGE_RUNTIME_DIR" ]]; then
      runtime_file="$APPIMAGE_RUNTIME_DIR/runtime-${appimage_arch}"
      if [[ ! -f "$runtime_file" ]]; then
        echo "dist: AppImage runtime not found: $runtime_file" >&2
        exit 1
      fi
      appimagetool_args+=(--runtime-file "$runtime_file")
    fi

    APPIMAGE_EXTRACT_AND_RUN=1 ARCH="$appimage_arch" \
      "$APPIMAGETOOL" "${appimagetool_args[@]}" "$appdir" "$DIST/${asset}.AppImage"
    chmod 0755 "$DIST/${asset}.AppImage"
  fi
done

(
  cd "$DIST"
  shopt -s nullglob
  sha256sum ./*.tar.gz ./*.deb ./*.rpm ./*.pkg.tar.zst ./*.AppImage > checksums.txt
)

echo "dist: wrote $(ls "$DIST" | wc -l) files to $DIST"
