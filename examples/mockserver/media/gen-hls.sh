#!/usr/bin/env bash
# Derives the HLS fixture from sample.mp4 without re-encoding: hls/media.m3u8 and its MPEG-TS segments, plus the one-variant
# hls/master.m3u8 that points at segment/media.m3u8 (the mock serves the media playlist and the segments under .../segment/).
# The output is committed; run this only to change it. Needs ffmpeg.
#
# Usage: media/gen-hls.sh [FFMPEG]
set -euo pipefail

ffmpeg=${1:-ffmpeg}
here=$(cd "$(dirname "$0")" && pwd)

rm -rf "$here/hls"
mkdir -p "$here/hls"
"$ffmpeg" -y -hide_banner -loglevel error -i "$here/sample.mp4" -c copy -map_metadata -1 -fflags +bitexact \
	-f hls -hls_time 3 -hls_playlist_type vod -hls_segment_type mpegts \
	-hls_segment_filename "$here/hls/seg%d.ts" "$here/hls/media.m3u8"
printf '#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=300000,RESOLUTION=320x240\nsegment/media.m3u8\n' >"$here/hls/master.m3u8"
ls -l "$here/hls"
