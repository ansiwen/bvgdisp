#!/bin/sh
# Builds MicroPython firmware for the Interstate 75 W (RP2350) with bvgdisp
# frozen in: firmware/dist/bvgdisp-i75w_rp2350.uf2
#
# Needs git, cmake, python3 and arm-none-eabi-gcc (Ubuntu: cmake
# gcc-arm-none-eabi libnewlib-arm-none-eabi). The dependencies are fetched
# into firmware/.deps on the first run.
set -e

# Pinned dependencies: update them deliberately, not by accident
MICROPYTHON=pimoroni/micropython@725235d49042b9c6687588d9fea0b49bdea2755d     # cyw43-dynamic-pins, v1.29.0
INTERSTATE75=pimoroni/interstate75@c84cdf4dc637bb98afc6806b2bde115ee09562dd   # i75w_rp2350 board
PIMORONI_PICO=ansiwen/pimoroni-pico@hub75-spwm  # hub75-spwm: Hub75SPWM

HERE=$(cd "$(dirname "$0")" && pwd)
SRC=$HERE/../src
DEPS=$HERE/.deps
BUILD=$HERE/build
JOBS=${JOBS:-$(nproc 2>/dev/null || echo 4)}

# fetch <owner/repo@commit> <dir>: a shallow checkout of exactly that commit
fetch() {
    if [ "$(git -C "$2" rev-parse HEAD 2>/dev/null)" = "${1#*@}" ]; then
        return
    fi
    rm -rf "$2"
    git init -q "$2"
    git -C "$2" fetch -q --depth 1 "https://github.com/${1%@*}" "${1#*@}"
    git -C "$2" checkout -q FETCH_HEAD
}

fetch "$MICROPYTHON" "$DEPS/micropython"
for module in pico-sdk cyw43-driver lwip mbedtls micropython-lib tinyusb btstack; do
    git -C "$DEPS/micropython" submodule update -q --init --depth 1 "lib/$module"
done
fetch "$INTERSTATE75" "$DEPS/interstate75"
fetch "$PIMORONI_PICO" "$DEPS/pimoroni-pico"
git -C "$DEPS/pimoroni-pico" submodule update -q --init --depth 1

# picotool and pioasm are host tools that the pico-sdk otherwise fetches and
# builds in every build (about 25 s). Keep them in .deps, once per SDK
# version: the SDK installs picotool into PICOTOOL_FETCH_FROM_GIT_PATH and
# finds it there the next time, and it finds pioasm through pioasm_DIR.
TOOLS=$DEPS/sdk-tools-$(git -C "$DEPS/micropython/lib/pico-sdk" rev-parse --short HEAD)
PIOASM_DIR_ARG=
if [ -f "$TOOLS/pioasm/pioasmConfig.cmake" ]; then
    PIOASM_DIR_ARG=-Dpioasm_DIR=$TOOLS/pioasm
fi

mkdir -p "$BUILD" "$HERE/dist"
python3 "$HERE/mkassets.py" "$BUILD/frozen_assets.py" "$SRC" assets
make -C "$DEPS/micropython/mpy-cross" -j "$JOBS" >/dev/null

BOARD=$DEPS/interstate75/boards/i75w_rp2350
# The board only has these as C macros in its mpconfigboard.h (flash storage
# = flash size - 2 MB), but the linker script needs them as symbols. Keep them
# in sync with the header; without them the linker's firmware/filesystem
# overlap check is off. The flash size also works around old ld versions
# (eg. Homebrew's 10.3) that can't parse the header's "(4 * 1024 * 1024)".
FLASH_SIZE=$((4 * 1024 * 1024))
FLASH_STORAGE=$((FLASH_SIZE - 2 * 1024 * 1024))
# Shown in the REPL banner
export MICROPY_GIT_TAG="bvgdisp $(git -C "$HERE" describe --always --dirty 2>/dev/null || echo unknown)"
export MICROPY_GIT_HASH="$MICROPY_GIT_TAG"
cmake -Wno-dev -S "$DEPS/micropython/ports/rp2" -B "$BUILD/rp2" \
    -DMICROPY_BOARD=i75w_rp2350 \
    -DMICROPY_BOARD_DIR="$BOARD" \
    -DUSER_C_MODULES="$BOARD/usermodules.cmake" \
    -DPIMORONI_PICO_PATH="$DEPS/pimoroni-pico" \
    -DMICROPY_FROZEN_MANIFEST="$HERE/manifest.py" \
    -DPICO_FLASH_SIZE_BYTES=$FLASH_SIZE \
    -DCMAKE_EXE_LINKER_FLAGS=-Wl,--defsym=__micropy_flash_storage_bytes__=$FLASH_STORAGE \
    -DPICO_BUILD_DOCS=0 \
    -DPICO_NO_COPRO_DIS=1 \
    -DPICOTOOL_FETCH_FROM_GIT_PATH="$TOOLS" \
    $PIOASM_DIR_ARG
cmake --build "$BUILD/rp2" -j "$JOBS"
# keep what's installed, not picotool's sources and build
rm -rf "$TOOLS/picotool-src" "$TOOLS/picotool-build" "$TOOLS/picotool-subbuild"
if [ -z "$PIOASM_DIR_ARG" ] && [ -d "$BUILD/rp2/pioasm-install/pioasm" ]; then
    cp -R "$BUILD/rp2/pioasm-install/pioasm" "$TOOLS/pioasm"
fi

cp "$BUILD/rp2/firmware.uf2" "$HERE/dist/bvgdisp-i75w_rp2350.uf2"
echo "Built $HERE/dist/bvgdisp-i75w_rp2350.uf2"
