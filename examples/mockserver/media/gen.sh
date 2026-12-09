#!/usr/bin/env bash
# Generates sample.mp4, the one media file the mock server serves: six seconds of a test pattern and a tone, H.264 (baseline)
# and AAC in a fast-start MP4, so every platform's player opens it and a range request works from the first byte.
# The output is committed; run this only to change it. Needs ffmpeg with libx264.
#
# Usage: media/gen.sh [FFMPEG]
set -euo pipefail

ffmpeg=${1:-ffmpeg}
here=$(cd "$(dirname "$0")" && pwd)

"$ffmpeg" -y -hide_banner -loglevel error \
	-f lavfi -i "testsrc2=size=320x240:rate=24:duration=6" \
	-f lavfi -i "sine=frequency=440:sample_rate=44100:duration=6" \
	-c:v libx264 -profile:v baseline -level 3.0 -pix_fmt yuv420p -preset veryslow -crf 30 -g 24 \
	-c:a aac -b:a 32k -ac 1 \
	-map_metadata -1 -fflags +bitexact -flags:v +bitexact -flags:a +bitexact \
	-movflags +faststart -shortest "$here/sample.mp4"
ls -l "$here/sample.mp4"
