(() => {
  "use strict";

  const PROTO_VERSION = 1;
  const HEADER_SIZE = 12;
  const Frame = {
    VideoConfig: 0x01,
    VideoKeyframe: 0x02,
    VideoPFrame: 0x03,
    ScreenMeta: 0x04,
    ClipboardEvent: 0x05,
    Pong: 0x06,
    VideoJPEG: 0x07,
    TouchEvent: 0x10,
    ScrollEvent: 0x11,
    KeyEvent: 0x12,
    TextInject: 0x13,
    SetClipboard: 0x14,
    SetQuality: 0x15,
    Ping: 0x16,
    DeviceCommand: 0x17,
  };
  const TouchAction = { Down: 0, Up: 1, Move: 2, Cancel: 3 };
  const DeviceCmd = { ScreenPowerOff: 2, VolumeUp: 5, VolumeDown: 6 };

  const $ = (id) => document.getElementById(id);
  const canvas = $("screen");
  const ctx2d = canvas.getContext("2d");
  const canvasWrap = $("canvas-wrap");
  const emptyStage = $("empty-stage");
  const highlightBox = $("highlight-box");

  const state = {
    devices: [],
    activeSerial: new URLSearchParams(location.search).get("serial") || "",
    ws: null,
    pingTimer: null,
    statsTimer: null,
    codedW: 0,
    codedH: 0,
    physW: 0,
    physH: 0,
    decoder: null,
    spsPps: null,
    frameCountWindow: 0,
    lastFpsTick: performance.now(),
    snapshot: null,
    webviews: [],
    activeWebView: null,
    activePointerId: null,
    lastTouchPoint: null,
    recorder: null,
    recordChunks: [],
    gridWallOpen: false,
    wallStreams: [],
  };

  function encodeFrame(type, flags, tsUs, payload) {
    const body = payload ? new Uint8Array(payload) : new Uint8Array(0);
    const buf = new ArrayBuffer(HEADER_SIZE + body.byteLength);
    const view = new DataView(buf);
    view.setUint8(0, PROTO_VERSION);
    view.setUint8(1, type);
    view.setUint16(2, flags & 0xffff, false);
    view.setBigUint64(4, BigInt(Math.max(0, Math.floor(tsUs))), false);
    new Uint8Array(buf, HEADER_SIZE).set(body);
    return buf;
  }

  function encodeTouch(action, pointerId, x, y, screenW, screenH) {
    const pl = new ArrayBuffer(14);
    const v = new DataView(pl);
    v.setUint32(0, pointerId >>> 0, false);
    v.setUint16(4, Math.max(0, Math.min(screenW - 1, Math.round(x))), false);
    v.setUint16(6, Math.max(0, Math.min(screenH - 1, Math.round(y))), false);
    v.setUint16(8, screenW, false);
    v.setUint16(10, screenH, false);
    v.setUint16(12, action === TouchAction.Up ? 0 : 65535, false);
    return encodeFrame(Frame.TouchEvent, action, Date.now() * 1000, pl);
  }

  function encodeScroll(x, y, screenW, screenH, hScroll, vScroll) {
    const pl = new ArrayBuffer(16);
    const v = new DataView(pl);
    v.setUint16(0, Math.max(0, Math.min(screenW - 1, Math.round(x))), false);
    v.setUint16(2, Math.max(0, Math.min(screenH - 1, Math.round(y))), false);
    v.setUint16(4, screenW, false);
    v.setUint16(6, screenH, false);
    v.setInt32(8, Math.round(hScroll), false);
    v.setInt32(12, Math.round(vScroll), false);
    return encodeFrame(Frame.ScrollEvent, 0, Date.now() * 1000, pl);
  }

  function encodeSetQuality(preset) {
    const map = {
      fluent: { maxSize: 544, bitRate: 1500000, maxFps: 15 },
      hd: { maxSize: 720, bitRate: 2500000, maxFps: 24 },
      original: { maxSize: 1080, bitRate: 4000000, maxFps: 30 },
    };
    const cfg = map[preset] || map.hd;
    const pl = new ArrayBuffer(6);
    const v = new DataView(pl);
    v.setUint16(0, cfg.maxSize, false);
    v.setUint32(2, cfg.bitRate, false);
    return encodeFrame(Frame.SetQuality, cfg.maxFps, Date.now() * 1000, pl);
  }

  function extractAvcCodec(annexB) {
    const fallback = "avc1.42e01f";
    if (!annexB || annexB.length < 7) return fallback;
    const findStart = (offset) => {
      for (let i = offset; i <= annexB.length - 3; i++) {
        if (annexB[i] === 0 && annexB[i + 1] === 0) {
          if (annexB[i + 2] === 1) return { s: i, n: i + 3 };
          if (i + 3 < annexB.length && annexB[i + 2] === 0 && annexB[i + 3] === 1) return { s: i, n: i + 4 };
        }
      }
      return null;
    };
    let cursor = 0;
    while (cursor < annexB.length) {
      const sc = findStart(cursor);
      if (!sc || sc.n >= annexB.length) break;
      const next = findStart(sc.n + 1);
      const end = next ? next.s : annexB.length;
      const hdr = annexB[sc.n];
      if ((hdr & 0x80) === 0 && (hdr & 0x1f) === 7) {
        const rbsp = [];
        let zeros = 0;
        for (let i = sc.n + 1; i < end && rbsp.length < 3; i++) {
          const b = annexB[i];
          if (zeros === 2 && b === 0x03) { zeros = 0; continue; }
          rbsp.push(b);
          zeros = b === 0 ? zeros + 1 : 0;
        }
        if (rbsp.length === 3) {
          const hex = (n) => (n & 0xff).toString(16).padStart(2, "0");
          return `avc1.${hex(rbsp[0])}${hex(rbsp[1])}${hex(rbsp[2])}`;
        }
        return fallback;
      }
      cursor = end;
    }
    return fallback;
  }

  function resetDecoder() {
    if (state.decoder) { try { state.decoder.close(); } catch {} state.decoder = null; }
    state.spsPps = null;
    state.needsKeyframe = true;
  }

  function ensureWebCodecs(spsPps) {
    resetDecoder();
    state.spsPps = new Uint8Array(spsPps);
    if (typeof window.VideoDecoder !== "function" || typeof window.EncodedVideoChunk !== "function") {
      $("hud-decoder").textContent = window.isSecureContext ? "WebCodecs unavailable" : "Use localhost/HTTPS for H.264";
      return;
    }
    const codec = extractAvcCodec(state.spsPps);
    state.needsKeyframe = true;
    state.decoder = new window.VideoDecoder({
      output: (frame) => {
        if (canvas.width !== frame.displayWidth || canvas.height !== frame.displayHeight) {
          canvas.width = frame.displayWidth;
          canvas.height = frame.displayHeight;
        }
        ctx2d.drawImage(frame, 0, 0, canvas.width, canvas.height);
        frame.close();
        recordRenderedFrame();
      },
      error: () => {
        const cached = state.spsPps;
        resetDecoder();
        if (cached && cached.byteLength > 0) {
          try { ensureWebCodecs(cached); } catch {}
        }
      },
    });
    state.decoder.configure({ codec, optimizeForLatency: true, hardwareAcceleration: "prefer-hardware" });
    $("hud-decoder").textContent = `WebCodecs GPU (${codec})`;
  }

  function feedH264(isKey, tsUs, nalu) {
    if (!state.decoder || state.decoder.state !== "configured") return;
    if (state.needsKeyframe && !isKey) return;
    if (!isKey && state.decoder.decodeQueueSize > 8) {
      state.needsKeyframe = true;
      return;
    }
    let chunkData = nalu;
    if (isKey) {
      state.needsKeyframe = false;
      if (state.spsPps && state.spsPps.byteLength > 0) {
        const merged = new Uint8Array(state.spsPps.byteLength + nalu.byteLength);
        merged.set(state.spsPps, 0);
        merged.set(nalu, state.spsPps.byteLength);
        chunkData = merged;
      }
    }
    try {
      state.decoder.decode(new window.EncodedVideoChunk({ type: isKey ? "key" : "delta", timestamp: Number(tsUs), data: chunkData }));
    } catch {
      state.needsKeyframe = true;
    }
  }

  let jpegBusy = false;
  let pendingJPEG = null;
  function feedJPEG(jpegBytes) {
    if (state.decoder) resetDecoder();
    if (jpegBusy) {
      pendingJPEG = new Uint8Array(jpegBytes);
      return;
    }
    jpegBusy = true;
    $("hud-decoder").textContent = "Harmony Stream (JPEG)";
    const blob = new Blob([jpegBytes], { type: "image/jpeg" });
    createImageBitmap(blob).then((bmp) => {
      if (canvas.width !== bmp.width || canvas.height !== bmp.height) {
        canvas.width = bmp.width;
        canvas.height = bmp.height;
      }
      ctx2d.drawImage(bmp, 0, 0);
      bmp.close();
      recordRenderedFrame();
    }).catch(() => {}).finally(() => {
      jpegBusy = false;
      if (pendingJPEG) {
        const next = pendingJPEG;
        pendingJPEG = null;
        feedJPEG(next);
      }
    });
  }

  function recordRenderedFrame() {
    state.frameCountWindow++;
    const now = performance.now();
    if (now - state.lastFpsTick >= 1000) {
      const fps = Math.round((state.frameCountWindow * 1000) / (now - state.lastFpsTick));
      $("hud-fps").textContent = `${fps} fps`;
      state.frameCountWindow = 0;
      state.lastFpsTick = now;
    }
  }

  function handleBinaryFrame(ab) {
    if (ab.byteLength < HEADER_SIZE) return;
    const view = new DataView(ab);
    if (view.getUint8(0) !== PROTO_VERSION) return;
    const type = view.getUint8(1);
    const tsUs = view.getBigUint64(4, false);
    const payload = new Uint8Array(ab, HEADER_SIZE);

    switch (type) {
      case Frame.ScreenMeta:
        if (payload.byteLength >= 8) {
          const pv = new DataView(ab, HEADER_SIZE, 8);
          state.codedW = pv.getUint16(0, false);
          state.codedH = pv.getUint16(2, false);
          state.physW = pv.getUint16(4, false) || state.codedW;
          state.physH = pv.getUint16(6, false) || state.codedH;
        }
        break;
      case Frame.VideoConfig:
        ensureWebCodecs(payload);
        break;
      case Frame.VideoKeyframe:
        feedH264(true, tsUs, payload);
        break;
      case Frame.VideoPFrame:
        feedH264(false, tsUs, payload);
        break;
      case Frame.VideoJPEG:
        feedJPEG(payload);
        break;
      case Frame.Pong: {
        const rtt = Math.max(0, Math.round(Date.now() - Number(tsUs) / 1000));
        $("hud-rtt").textContent = `${rtt} ms`;
        break;
      }
    }
  }

  function sendWS(buf) {
    if (state.ws && state.ws.readyState === WebSocket.OPEN) state.ws.send(buf);
  }

  function stopActiveRecording() {
    if (state.recorder && state.recorder.state === "recording") {
      try { state.recorder.stop(); } catch {}
    }
    if (state.recordStream) {
      try { state.recordStream.getTracks().forEach((t) => t.stop()); } catch {}
      state.recordStream = null;
    }
    const btn = $("btn-record");
    if (btn) { btn.classList.remove("recording"); btn.textContent = "Record"; }
  }

  function disconnectStream() {
    stopActiveRecording();
    if (state.pingTimer) { clearInterval(state.pingTimer); state.pingTimer = null; }
    if (state.statsTimer) { clearInterval(state.statsTimer); state.statsTimer = null; }
    if (state.ws) { try { state.ws.close(); } catch {} state.ws = null; }
    state.activePointerId = null;
    state.lastTouchPoint = null;
    pendingJPEG = null;
    resetDecoder();
    $("stream-dot").className = "status-dot";
    $("hud-decoder").textContent = "Disconnected";
    $("hud-fps").textContent = "0 fps";
    $("hud-rtt").textContent = "-- ms";
  }

  function resetInspectorState() {
    state.snapshot = null;
    state.webviews = [];
    state.activeWebView = null;
    highlightBox.style.display = "none";
    $("snapshot-meta").textContent = "No snapshot";
    $("tree-list").innerHTML = "";
    $("webview-meta").textContent = "Not scanned";
    $("webview-list").innerHTML = "";
    $("webview-out").textContent = "Select a target page and run JS...";
  }

  function connectDevice(serial) {
    if (state.gridWallOpen) closeGridWall();
    disconnectStream();
    if (state.activeSerial !== serial) resetInspectorState();
    state.activeSerial = serial;
    renderDeviceList();
    emptyStage.style.display = "none";
    canvasWrap.style.display = "inline-flex";
    highlightBox.style.display = "none";

    const url = new URL(location.href);
    url.searchParams.set("serial", serial);
    history.replaceState(null, "", url.toString());

    const wsProto = location.protocol === "https:" ? "wss:" : "ws:";
    const ws = new WebSocket(`${wsProto}//${location.host}/api/v1/devices/${encodeURIComponent(serial)}/stream`);
    ws.binaryType = "arraybuffer";
    state.ws = ws;
    $("stream-dot").className = "status-dot warn";
    $("hud-decoder").textContent = "Connecting...";

    ws.onopen = () => {
      $("stream-dot").className = "status-dot live";
      state.pingTimer = setInterval(() => sendWS(encodeFrame(Frame.Ping, 0, Date.now() * 1000)), 2500);
      pollPoolStats();
      state.statsTimer = setInterval(pollPoolStats, 3000);
    };
    ws.onmessage = (ev) => { if (ev.data instanceof ArrayBuffer) handleBinaryFrame(ev.data); };
    ws.onclose = () => {
      if (state.ws === ws) {
        if (state.pingTimer) { clearInterval(state.pingTimer); state.pingTimer = null; }
        if (state.statsTimer) { clearInterval(state.statsTimer); state.statsTimer = null; }
        state.activePointerId = null;
        state.lastTouchPoint = null;
        state.ws = null;
        $("stream-dot").className = "status-dot";
        $("hud-decoder").textContent = "Stream Closed";
      }
    };
  }

  function mapPoint(ev) {
    const rect = canvas.getBoundingClientRect();
    const w = state.codedW || canvas.width || 360;
    const h = state.codedH || canvas.height || 780;
    const rx = Math.max(0, Math.min(1, (ev.clientX - rect.left) / Math.max(1, rect.width)));
    const ry = Math.max(0, Math.min(1, (ev.clientY - rect.top) / Math.max(1, rect.height)));
    return { x: Math.floor(rx * (w - 1)), y: Math.floor(ry * (h - 1)), w, h };
  }

  canvas.addEventListener("pointerdown", (ev) => {
    if (!state.ws || ev.button !== 0) return;
    ev.preventDefault();
    state.activePointerId = ev.pointerId;
    const pt = mapPoint(ev);
    state.lastTouchPoint = pt;
    try { canvas.setPointerCapture(ev.pointerId); } catch {}
    sendWS(encodeTouch(TouchAction.Down, 0, pt.x, pt.y, pt.w, pt.h));
  });

  window.addEventListener("pointermove", (ev) => {
    if (state.activePointerId !== ev.pointerId) return;
    const pt = mapPoint(ev);
    if (state.lastTouchPoint && state.lastTouchPoint.x === pt.x && state.lastTouchPoint.y === pt.y) return;
    state.lastTouchPoint = pt;
    sendWS(encodeTouch(TouchAction.Move, 0, pt.x, pt.y, pt.w, pt.h));
  });

  function finishPointer(ev, cancelled) {
    if (state.activePointerId !== ev.pointerId) return;
    const pt = mapPoint(ev);
    state.activePointerId = null;
    state.lastTouchPoint = null;
    sendWS(encodeTouch(cancelled ? TouchAction.Cancel : TouchAction.Up, 0, pt.x, pt.y, pt.w, pt.h));
  }
  window.addEventListener("pointerup", (ev) => finishPointer(ev, false));
  window.addEventListener("pointercancel", (ev) => finishPointer(ev, true));

  canvas.addEventListener("wheel", (ev) => {
    if (!state.ws) return;
    ev.preventDefault();
    const pt = mapPoint(ev);
    const mult = ev.deltaMode === 1 ? 32 : 1;
    sendWS(encodeScroll(pt.x, pt.y, pt.w, pt.h, -ev.deltaX * mult, -ev.deltaY * mult));
  }, { passive: false });

  function toggleRecord() {
    const btn = $("btn-record");
    if (state.recorder && state.recorder.state === "recording") {
      stopActiveRecording();
      return;
    }
    if (!state.activeSerial || !state.ws) return;
    if (typeof canvas.captureStream !== "function" || typeof window.MediaRecorder !== "function") return;
    const candidates = ["video/webm;codecs=vp9", "video/webm;codecs=vp8", "video/webm", "video/mp4"];
    let mimeType = "";
    if (typeof MediaRecorder.isTypeSupported === "function") {
      mimeType = candidates.find((m) => MediaRecorder.isTypeSupported(m)) || "";
    }
    try {
      state.recordChunks = [];
      const stream = canvas.captureStream(30);
      state.recordStream = stream;
      const rec = mimeType ? new MediaRecorder(stream, { mimeType }) : new MediaRecorder(stream);
      const ext = (mimeType || "").includes("mp4") ? "mp4" : "webm";
      rec.ondataavailable = (ev) => { if (ev.data && ev.data.size > 0) state.recordChunks.push(ev.data); };
      rec.onstop = () => {
        if (state.recordStream) {
          try { state.recordStream.getTracks().forEach((t) => t.stop()); } catch {}
          state.recordStream = null;
        }
        if (state.recordChunks.length === 0) return;
        const blob = new Blob(state.recordChunks, { type: mimeType || "video/webm" });
        const a = document.createElement("a");
        a.href = URL.createObjectURL(blob);
        a.download = `aero-harmony-${state.activeSerial || "recording"}-${Date.now()}.${ext}`;
        a.click();
        setTimeout(() => URL.revokeObjectURL(a.href), 5000);
      };
      rec.start(250);
      state.recorder = rec;
      btn.classList.add("recording");
      btn.textContent = "Stop Rec";
    } catch (err) {
      $("hud-decoder").textContent = `Record unsupported: ${err.message || err}`;
    }
  }

  function closeGridWall() {
    for (const item of state.wallStreams) {
      try { item.ws.close(); } catch {}
      try { if (item.decoder) item.decoder.close(); } catch {}
    }
    state.wallStreams = [];
    state.gridWallOpen = false;
    $("grid-wall").style.display = "none";
    $("grid-wall").innerHTML = "";
    $("btn-grid-wall").classList.remove("primary");
    if (state.activeSerial) canvasWrap.style.display = "inline-flex";
    else emptyStage.style.display = "block";
  }

  function openGridWall() {
    state.gridWallOpen = true;
    $("btn-grid-wall").classList.add("primary");
    canvasWrap.style.display = "none";
    emptyStage.style.display = "none";
    const wall = $("grid-wall");
    wall.innerHTML = "";
    wall.style.display = "grid";

    for (const d of state.devices) {
      const tile = document.createElement("div");
      tile.className = "wall-tile";
      tile.innerHTML = `<div class="wall-tile-head"><span>${escapeHtml(d.model || d.serial)}</span><span class="pill ok">${escapeHtml(d.osVersion || "HarmonyOS")}</span></div><canvas width="360" height="720"></canvas>`;
      const tc = tile.querySelector("canvas");
      const tctx = tc.getContext("2d");
      tile.onclick = () => { closeGridWall(); connectDevice(d.serial); };
      wall.appendChild(tile);

      const wsProto = location.protocol === "https:" ? "wss:" : "ws:";
      const ws = new WebSocket(`${wsProto}//${location.host}/api/v1/devices/${encodeURIComponent(d.serial)}/stream?readonly=1`);
      ws.binaryType = "arraybuffer";
      const slot = { ws, decoder: null, spsPps: null, needsKey: true, jpegBusy: false };
      state.wallStreams.push(slot);
      ws.onmessage = (ev) => {
        if (!(ev.data instanceof ArrayBuffer) || ev.data.byteLength < HEADER_SIZE) return;
        const view = new DataView(ev.data);
        const type = view.getUint8(1);
        const tsUs = view.getBigUint64(4, false);
        const pl = new Uint8Array(ev.data, HEADER_SIZE);
        if (type === Frame.VideoConfig && typeof window.VideoDecoder === "function") {
          if (slot.decoder) { try { slot.decoder.close(); } catch {} slot.decoder = null; }
          slot.spsPps = new Uint8Array(pl);
          slot.needsKey = true;
          slot.decoder = new window.VideoDecoder({
            output: (f) => {
              if (tc.width !== f.displayWidth || tc.height !== f.displayHeight) { tc.width = f.displayWidth; tc.height = f.displayHeight; }
              tctx.drawImage(f, 0, 0, tc.width, tc.height);
              f.close();
            },
            error: () => { slot.needsKey = true; },
          });
          slot.decoder.configure({ codec: extractAvcCodec(slot.spsPps), optimizeForLatency: true, hardwareAcceleration: "prefer-hardware" });
        } else if ((type === Frame.VideoKeyframe || type === Frame.VideoPFrame) && slot.decoder && slot.decoder.state === "configured") {
          const isKey = type === Frame.VideoKeyframe;
          if (slot.needsKey && !isKey) return;
          if (isKey) slot.needsKey = false;
          let chunkData = pl;
          if (isKey && slot.spsPps && slot.spsPps.byteLength > 0) {
            const merged = new Uint8Array(slot.spsPps.byteLength + pl.byteLength);
            merged.set(slot.spsPps, 0);
            merged.set(pl, slot.spsPps.byteLength);
            chunkData = merged;
          }
          try { slot.decoder.decode(new window.EncodedVideoChunk({ type: isKey ? "key" : "delta", timestamp: Number(tsUs), data: chunkData })); } catch { slot.needsKey = true; }
        } else if (type === Frame.VideoJPEG && !slot.jpegBusy) {
          slot.jpegBusy = true;
          createImageBitmap(new Blob([pl], { type: "image/jpeg" })).then((b) => {
            if (tc.width !== b.width || tc.height !== b.height) { tc.width = b.width; tc.height = b.height; }
            tctx.drawImage(b, 0, 0, tc.width, tc.height);
            b.close();
          }).catch(() => {}).finally(() => { slot.jpegBusy = false; });
        }
      };
    }
  }

  async function refreshDevices() {
    try {
      const res = await fetch("/api/v1/devices");
      if (!res.ok) return;
      const data = await res.json();
      state.devices = Array.isArray(data.devices) ? data.devices : [];
      $("device-count").textContent = String(state.devices.length);
      renderDeviceList();
      if (!state.activeSerial && state.devices.length === 1) connectDevice(state.devices[0].serial);
      else if (state.activeSerial && !state.ws && state.devices.some((d) => d.serial === state.activeSerial)) connectDevice(state.activeSerial);
    } catch {}
  }

  function renderDeviceList() {
    const root = $("device-list");
    root.innerHTML = "";
    if (state.devices.length === 0) {
      root.innerHTML = `<div class="device-meta" style="padding:12px;">No HarmonyOS NEXT device detected.<br/>Enable USB Debugging and accept the trust dialog on the device.</div>`;
      return;
    }
    for (const d of state.devices) {
      const card = document.createElement("div");
      card.className = "device-card" + (d.serial === state.activeSerial ? " active" : "");
      card.innerHTML = `
        <div class="device-title">
          <span>${escapeHtml(d.model || d.alias || "HarmonyOS Device")}</span>
          <span class="pill ok">${escapeHtml(d.osVersion || "HarmonyOS")}</span>
        </div>
        <div class="device-meta">${escapeHtml(d.serial)}</div>
        <div class="pill-row">
          <span class="pill">${escapeHtml(d.connectionType || "usb")}</span>
          ${d.width && d.height ? `<span class="pill">${d.width}x${d.height}</span>` : ""}
          ${d.sdkInt ? `<span class="pill ok">API ${d.sdkInt}</span>` : ""}
          ${typeof d.battery === "number" && d.battery >= 0 ? `<span class="pill">${d.battery}%</span>` : ""}
        </div>`;
      card.onclick = () => connectDevice(d.serial);
      root.appendChild(card);
    }
  }

  async function pollPoolStats() {
    if (!state.activeSerial) return;
    try {
      const res = await fetch("/api/v1/streams");
      const data = await res.json();
      const found = (data.streams || []).find((s) => s.serial === state.activeSerial);
      if (found) $("hud-viewers").textContent = `${found.viewers} tab${found.viewers === 1 ? "" : "s"}`;
    } catch {}
  }

  async function dumpUI() {
    if (!state.activeSerial) return;
    $("btn-dump-ui").disabled = true;
    $("snapshot-meta").textContent = "Dumping ArkUI tree...";
    try {
      const res = await fetch(`/api/v1/devices/${encodeURIComponent(state.activeSerial)}/ui-tree`);
      const data = await res.json();
      if (!res.ok) throw new Error(data.error || `HTTP ${res.status}`);
      state.snapshot = data;
      $("snapshot-meta").textContent = `${data.snapshotId || "-"} · ${(data.compactElements || []).length} els`;
      renderTree();
    } catch (err) {
      $("snapshot-meta").textContent = `Dump failed: ${err.message}`;
    } finally {
      $("btn-dump-ui").disabled = false;
    }
  }

  function renderTree() {
    const list = $("tree-list");
    list.innerHTML = "";
    const els = (state.snapshot && state.snapshot.compactElements) || [];
    const q = ($("tree-filter").value || "").trim().toLowerCase();
    for (const el of els) {
      const hay = `${el.ref} ${el.text || ""} ${el.contentDesc || ""} ${el.resourceId || ""} ${el.className || ""}`.toLowerCase();
      if (q && !hay.includes(q)) continue;
      const row = document.createElement("div");
      row.className = "el-row";
      row.innerHTML = `
        <div class="el-head">
          <span class="el-ref">${escapeHtml(el.ref)}</span>
          <span class="el-text">${escapeHtml(el.text || el.contentDesc || el.resourceId || el.className || "(unnamed)")}</span>
          <button style="padding:2px 6px;font-size:11px;">Tap</button>
        </div>
        <div class="el-sub">${escapeHtml(el.className || "")} · (${el.centerX}, ${el.centerY})</div>`;
      row.onmouseenter = () => showHighlight(el);
      row.onmouseleave = () => { highlightBox.style.display = "none"; };
      row.querySelector("button").onclick = async (ev) => {
        ev.stopPropagation();
        try {
          const res = await fetch(`/api/v1/devices/${encodeURIComponent(state.activeSerial)}/action`, {
            method: "POST",
            headers: { "Content-Type": "application/json" },
            body: JSON.stringify({ action: "tap", x: el.centerX, y: el.centerY }),
          });
          if (!res.ok) {
            const d = await res.json().catch(() => ({}));
            $("snapshot-meta").textContent = `Tap failed: ${d.error || res.status}`;
          }
        } catch (err) {
          $("snapshot-meta").textContent = `Tap failed: ${err.message}`;
        }
      };
      list.appendChild(row);
    }
  }

  function showHighlight(el) {
    if (!state.snapshot || !el || !el.bounds) return;
    const sw = state.snapshot.width || state.physW || state.codedW || 1;
    const sh = state.snapshot.height || state.physH || state.codedH || 1;
    const cw = canvas.clientWidth;
    const ch = canvas.clientHeight;
    if (!cw || !ch) return;
    highlightBox.style.left = `${(el.bounds.left / sw) * cw}px`;
    highlightBox.style.top = `${(el.bounds.top / sh) * ch}px`;
    highlightBox.style.width = `${Math.max(4, ((el.bounds.right - el.bounds.left) / sw) * cw)}px`;
    highlightBox.style.height = `${Math.max(4, ((el.bounds.bottom - el.bounds.top) / sh) * ch)}px`;
    highlightBox.style.display = "block";
  }

  async function scanWebViews() {
    if (!state.activeSerial) return;
    $("btn-scan-webviews").disabled = true;
    try {
      const res = await fetch(`/api/v1/devices/${encodeURIComponent(state.activeSerial)}/webviews`);
      const data = await res.json();
      if (!res.ok) throw new Error(data.error || `HTTP ${res.status}`);
      state.webviews = Array.isArray(data.webviews) ? data.webviews : [];
      $("webview-meta").textContent = `${state.webviews.length} ArkWeb page(s)`;
      renderWebViews();
    } catch (err) {
      $("webview-out").textContent = `Scan failed: ${err.message}`;
    } finally {
      $("btn-scan-webviews").disabled = false;
    }
  }

  function renderWebViews() {
    const list = $("webview-list");
    list.innerHTML = "";
    if (!state.activeWebView && state.webviews.length > 0) {
      state.activeWebView = state.webviews[0];
    }
    for (const wv of state.webviews) {
      const row = document.createElement("div");
      row.className = "el-row";
      if (state.activeWebView && state.activeWebView.id === wv.id) row.style.borderColor = "var(--accent)";
      row.innerHTML = `<div class="el-head"><span class="el-ref">${escapeHtml(wv.packageName || wv.socketName)}</span></div>
        <div class="el-text" style="margin-top:4px;">${escapeHtml(wv.title || "(untitled)")}</div>
        <div class="el-sub">${escapeHtml(wv.url || wv.id)}</div>`;
      row.onclick = () => { state.activeWebView = wv; renderWebViews(); };
      list.appendChild(row);
    }
  }

  async function evalWebViewJS() {
    if (!state.activeSerial) return;
    const expr = $("webview-expr").value.trim();
    if (!expr) return;
    const body = { expression: expr };
    if (state.activeWebView) {
      body.socketName = state.activeWebView.socketName;
      body.targetId = state.activeWebView.id;
    }
    $("webview-out").textContent = "Evaluating...";
    try {
      const res = await fetch(`/api/v1/devices/${encodeURIComponent(state.activeSerial)}/webviews/eval`, {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify(body),
      });
      const data = await res.json();
      $("webview-out").textContent = data.error ? `Error: ${data.error}` : `${data.result} (${data.type || "value"})`;
    } catch (err) {
      $("webview-out").textContent = `Error: ${err.message}`;
    }
  }

  function sendKeyCode(code) {
    if (!state.activeSerial) return;
    fetch(`/api/v1/devices/${encodeURIComponent(state.activeSerial)}/action`, {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify({ action: "keyEvent", keyCode: code }),
    });
  }

  function escapeHtml(s) {
    return String(s).replace(/[&<>"']/g, (c) => ({ "&": "&amp;", "<": "&lt;", ">": "&gt;", '"': "&quot;", "'": "&#39;" }[c]));
  }

  $("btn-refresh-devices").onclick = refreshDevices;
  $("btn-theme").onclick = () => {
    const cur = document.documentElement.getAttribute("data-theme");
    document.documentElement.setAttribute("data-theme", cur === "dark" ? "light" : "dark");
  };
  $("btn-open-tab").onclick = () => window.open(state.activeSerial ? `/?serial=${encodeURIComponent(state.activeSerial)}` : "/", "_blank", "noopener");
  $("btn-record").onclick = toggleRecord;
  $("btn-grid-wall").onclick = () => state.gridWallOpen ? closeGridWall() : openGridWall();
  $("quality-select").onchange = (ev) => sendWS(encodeSetQuality(ev.target.value));
  $("btn-back").onclick = () => sendKeyCode(4);
  $("btn-home").onclick = () => sendKeyCode(3);
  $("btn-recents").onclick = () => sendKeyCode(187);
  $("btn-lock").onclick = () => sendWS(encodeFrame(Frame.DeviceCommand, DeviceCmd.ScreenPowerOff, Date.now() * 1000));
  $("btn-vol-up").onclick = () => sendWS(encodeFrame(Frame.DeviceCommand, DeviceCmd.VolumeUp, Date.now() * 1000));
  $("btn-vol-down").onclick = () => sendWS(encodeFrame(Frame.DeviceCommand, DeviceCmd.VolumeDown, Date.now() * 1000));
  $("btn-shot").onclick = () => {
    if (!state.activeSerial) return;
    const a = document.createElement("a");
    a.href = `/api/v1/devices/${encodeURIComponent(state.activeSerial)}/screenshot`;
    a.download = `aero-harmony-${state.activeSerial}.jpg`;
    a.click();
  };
  $("btn-send-text").onclick = () => {
    if (!state.ws || state.ws.readyState !== WebSocket.OPEN) return;
    const text = $("text-input").value;
    if (!text) return;
    sendWS(encodeFrame(Frame.TextInject, 0, Date.now() * 1000, new TextEncoder().encode(text)));
    $("text-input").value = "";
  };
  $("btn-clipboard").onclick = () => {
    if (!state.ws || state.ws.readyState !== WebSocket.OPEN) return;
    const text = $("text-input").value;
    if (!text) return;
    sendWS(encodeFrame(Frame.SetClipboard, 1, Date.now() * 1000, new TextEncoder().encode(text)));
    $("text-input").value = "";
  };
  $("text-input").addEventListener("keydown", (ev) => { if (ev.key === "Enter") $("btn-send-text").click(); });
  $("btn-dump-ui").onclick = dumpUI;
  $("tree-filter").addEventListener("input", renderTree);
  $("btn-scan-webviews").onclick = scanWebViews;
  $("btn-eval-js").onclick = evalWebViewJS;

  $("tab-arkui").onclick = () => {
    $("tab-arkui").classList.add("active");
    $("tab-arkweb").classList.remove("active");
    $("panel-arkui").style.display = "flex";
    $("panel-arkweb").style.display = "none";
  };
  $("tab-arkweb").onclick = () => {
    $("tab-arkweb").classList.add("active");
    $("tab-arkui").classList.remove("active");
    $("panel-arkweb").style.display = "flex";
    $("panel-arkui").style.display = "none";
    scanWebViews();
  };

  refreshDevices();
})();
