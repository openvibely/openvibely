`video-preview.webm` is a generated one-second blue 64×64 VP8 video.
It contains no third-party media. The thumbnail layout test uses WebM so it
also runs in Chromium builds without proprietary H.264/AAC codecs.

Regenerate with FFmpeg:

```sh
ffmpeg -nostdin -hide_banner -loglevel error \
  -f lavfi -i color=c=blue:size=64x64:rate=10 \
  -t 1 -an -c:v libvpx -pix_fmt yuv420p -f webm video-preview.webm
```
