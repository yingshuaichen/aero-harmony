# Optional External H.264 Stream Helper Protocol (`AERO_HARMONY_H264_HELPER`)

By default, `aero-harmony` requires **zero device-side app installation** and streams HarmonyOS NEXT displays via:
1. `uitest start-daemon` push-mode `startCaptureScreen` JPEG frames over TCP `8012`, falling back to
2. Smart-FPS `snapshot_display` / `uitest screenCap`.

For teams who also want **30–60fps hardware-encoded H.264** via HarmonyOS Native `AVScreenCapture` (`libscreen_capture_capi`), `aero-harmony` exposes an open stdin/stdout helper hook:

```bash
export AERO_HARMONY_H264_HELPER=/path/to/harmony-h264-helper
aero-harmony up
```

## Invocation

`aero-harmony` invokes the helper with:

```text
<helper> --serial <udid> [--max-size <px>] [--fps <fps>] [--bitrate <bps>]
```

## Wire Format (stdout)

Each Access Unit emitted on `stdout` is length-prefixed:

```text
+--------------------+---------------------------------------+
| uint32 Big-Endian  | Annex-B H.264 NALU bytes              |
| payload byte len   | (starts with 0x00 00 00 01 or 00 00 01)
+--------------------+---------------------------------------+
```

`aero-harmony` automatically classifies:
- NAL types `7` / `8` (SPS / PPS) -> `0x01 FrameVideoConfig`
- NAL type `5` (IDR Keyframe) -> `0x02 FrameVideoKeyframe`
- Other video slices -> `0x03 FrameVideoPFrame`

and forwards them straight into `pkg/streampool` and the browser's hardware-accelerated WebCodecs `VideoDecoder`.
