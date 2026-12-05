package webcontrol

const indexHTML = `<!DOCTYPE html>
<html lang="en">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<title>Lithe Audio // Core Architecture Console</title>
<style>
  :root {
    --bg: #090a0f;
    --panel: #13161f;
    --panel-hover: #181d28;
    --border: rgba(255, 255, 255, 0.08);
    --border-subtle: rgba(255, 255, 255, 0.04);
    --text: #f8fafc;
    --text-muted: #94a3b8;
    --text-faint: #64748b;
    --accent: #38bdf8;
    --accent-glow: rgba(56, 189, 248, 0.12);
    --warn: #fbbf24;
    --ok: #34d399;
    --danger: #f87171;
    --font-mono: ui-monospace, "SF Mono", "JetBrains Mono", Menlo, Consolas, monospace;
    --font-sans: -apple-system, BlinkMacSystemFont, "Segoe UI", Roboto, system-ui, sans-serif;
  }
  * { box-sizing: border-box; margin: 0; padding: 0; }
  body {
    background: var(--bg);
    color: var(--text);
    font-family: var(--font-sans);
    font-size: 13px;
    line-height: 1.5;
    padding: 1.5rem 2rem;
    -webkit-font-smoothing: antialiased;
  }
  header {
    display: flex;
    justify-content: space-between;
    align-items: center;
    padding-bottom: 1.25rem;
    border-bottom: 1px solid var(--border);
    margin-bottom: 1.5rem;
  }
  .brand {
    font-family: var(--font-mono);
    font-size: 0.85rem;
    letter-spacing: 0.14em;
    font-weight: 600;
    text-transform: uppercase;
    color: var(--text);
  }
  .brand span {
    color: var(--accent);
  }
  .status-pill {
    display: inline-flex;
    align-items: center;
    gap: 0.45rem;
    font-family: var(--font-mono);
    font-size: 0.72rem;
    letter-spacing: 0.05em;
    padding: 0.25rem 0.65rem;
    border-radius: 999px;
    background: rgba(255, 255, 255, 0.04);
    border: 1px solid var(--border);
    color: var(--text-muted);
  }
  .dot {
    width: 6px;
    height: 6px;
    border-radius: 50%;
    background: var(--ok);
    box-shadow: 0 0 8px var(--ok);
  }
  .dot.warn { background: var(--warn); box-shadow: 0 0 8px var(--warn); }
  .dot.danger { background: var(--danger); box-shadow: 0 0 8px var(--danger); }
  
  /* Studio Hub Control Bar */
  .control-hub {
    display: flex;
    flex-direction: column;
    gap: 0.9rem;
    background: var(--panel);
    border: 1px solid var(--border);
    border-radius: 0.75rem;
    padding: 1rem 1.25rem;
    margin-bottom: 1.75rem;
  }
  .hub-row {
    display: flex;
    flex-wrap: wrap;
    align-items: center;
    gap: 0.6rem;
  }
  .hub-label {
    font-family: var(--font-mono);
    font-size: 0.7rem;
    text-transform: uppercase;
    letter-spacing: 0.08em;
    color: var(--text-faint);
    margin-right: 0.25rem;
  }
  .divider {
    width: 1px;
    height: 1.5rem;
    background: var(--border);
    margin: 0 0.5rem;
  }
  
  /* Buttons & Segmented Controls */
  button {
    font-family: var(--font-mono);
    font-size: 0.75rem;
    letter-spacing: 0.04em;
    background: rgba(255, 255, 255, 0.03);
    color: var(--text);
    border: 1px solid var(--border);
    border-radius: 0.375rem;
    padding: 0.45rem 0.85rem;
    cursor: pointer;
    transition: all 0.15s ease;
  }
  button:hover:not(:disabled) {
    background: rgba(255, 255, 255, 0.07);
    border-color: rgba(255, 255, 255, 0.2);
  }
  button:active:not(:disabled) {
    transform: translateY(1px);
  }
  button.accent {
    background: var(--accent-glow);
    border-color: var(--accent);
    color: var(--accent);
  }
  button.danger {
    background: rgba(248, 113, 113, 0.1);
    border-color: var(--danger);
    color: var(--danger);
  }
  button:disabled {
    opacity: 0.4;
    cursor: not-allowed;
  }
  select, input[type="text"], input[type="file"] {
    font-family: var(--font-mono);
    font-size: 0.75rem;
    background: #0c0e14;
    color: var(--text);
    border: 1px solid var(--border);
    border-radius: 0.375rem;
    padding: 0.42rem 0.65rem;
    outline: none;
  }
  select:focus, input[type="text"]:focus {
    border-color: var(--accent);
  }
  
  /* Speaker Grid */
  .grid {
    display: grid;
    grid-template-columns: repeat(auto-fit, minmax(420px, 1fr));
    gap: 1.25rem;
  }
  .card {
    background: var(--panel);
    border: 1px solid var(--border);
    border-radius: 0.75rem;
    padding: 1.25rem;
    transition: border-color 0.2s ease, opacity 0.2s ease;
    display: flex;
    flex-direction: column;
    gap: 0.85rem;
  }
  .card:hover {
    border-color: rgba(255, 255, 255, 0.14);
  }
  .card.standby {
    opacity: 0.55;
    border-style: dashed;
    border-color: var(--border);
  }
  
  .card-top {
    display: flex;
    justify-content: space-between;
    align-items: center;
  }
  .card-title {
    display: flex;
    align-items: center;
    gap: 0.6rem;
  }
  .card-title input[type="checkbox"] {
    accent-color: var(--accent);
    width: 14px;
    height: 14px;
    cursor: pointer;
  }
  .card-name {
    font-size: 0.95rem;
    font-weight: 600;
    color: var(--text);
    letter-spacing: -0.01em;
  }
  .speaker-type-tag {
    font-family: var(--font-mono);
    font-size: 0.68rem;
    padding: 0.15rem 0.45rem;
    border-radius: 4px;
    background: rgba(255, 255, 255, 0.05);
    color: var(--accent);
    margin-left: 0.5rem;
  }
  
  /* Segmented Mode Switcher */
  .segmented {
    display: flex;
    background: rgba(0, 0, 0, 0.25);
    border: 1px solid var(--border);
    border-radius: 0.375rem;
    padding: 2px;
    gap: 2px;
  }
  .seg-btn {
    flex: 1;
    font-size: 0.68rem;
    font-family: var(--font-mono);
    text-transform: uppercase;
    letter-spacing: 0.04em;
    padding: 0.32rem 0.45rem;
    background: transparent;
    border: none;
    border-radius: 0.25rem;
    color: var(--text-muted);
    cursor: pointer;
    text-align: center;
  }
  .seg-btn:hover:not(:disabled) {
    background: rgba(255, 255, 255, 0.05);
    color: var(--text);
  }
  .seg-btn.active {
    background: rgba(56, 189, 248, 0.15);
    color: var(--accent);
    font-weight: 600;
  }
  
  /* Control Rows */
  .control-row {
    display: flex;
    justify-content: space-between;
    align-items: center;
    padding: 0.35rem 0;
    border-top: 1px solid var(--border-subtle);
  }
  .control-label {
    font-family: var(--font-mono);
    font-size: 0.72rem;
    color: var(--text-muted);
    text-transform: uppercase;
    letter-spacing: 0.05em;
  }
  .control-slider {
    display: flex;
    align-items: center;
    gap: 0.6rem;
  }
  input[type="range"] {
    -webkit-appearance: none;
    appearance: none;
    width: 130px;
    height: 4px;
    background: rgba(255, 255, 255, 0.1);
    border-radius: 2px;
    outline: none;
  }
  input[type="range"]::-webkit-slider-thumb {
    -webkit-appearance: none;
    appearance: none;
    width: 12px;
    height: 12px;
    border-radius: 50%;
    background: var(--text);
    border: 1px solid rgba(0, 0, 0, 0.5);
    cursor: pointer;
    transition: background 0.15s ease;
  }
  input[type="range"]::-webkit-slider-thumb:hover {
    background: var(--accent);
  }
  .slider-val {
    font-family: var(--font-mono);
    font-size: 0.72rem;
    color: var(--text);
    width: 2.4rem;
    text-align: right;
  }

  /* Active Stream Banners */
  .stream-banner {
    display: flex;
    justify-content: space-between;
    align-items: center;
    padding: 0.45rem 0.65rem;
    border-radius: 0.375rem;
    font-family: var(--font-mono);
    font-size: 0.72rem;
    letter-spacing: 0.04em;
  }
  .banner-idle {
    background: rgba(255, 255, 255, 0.03);
    border: 1px solid var(--border-subtle);
    color: var(--text-muted);
  }
  .banner-active {
    background: rgba(56, 189, 248, 0.1);
    border: 1px solid var(--accent);
    color: var(--accent);
  }
  .banner-alert {
    background: rgba(251, 191, 36, 0.12);
    border: 1px solid var(--warn);
    color: var(--warn);
  }
  .banner-siren {
    background: rgba(248, 113, 113, 0.15);
    border: 1px solid var(--danger);
    color: var(--danger);
    animation: pulse 1.8s infinite;
  }
  .banner-aux {
    background: rgba(168, 85, 247, 0.14);
    border: 1px solid #c084fc;
    color: #e9d5ff;
  }
  .tiny-btn {
    font-family: var(--font-mono);
    font-size: 0.68rem;
    letter-spacing: 0.03em;
    padding: 0.2rem 0.45rem;
    border-radius: 4px;
    background: rgba(255, 255, 255, 0.05);
    border: 1px solid var(--border);
    color: var(--text);
    cursor: pointer;
  }
  .tiny-btn:hover:not(:disabled) {
    background: rgba(255, 255, 255, 0.1);
  }
  .tiny-btn.accent {
    background: var(--accent-glow);
    border-color: var(--accent);
    color: var(--accent);
  }
  .tiny-btn.danger {
    background: rgba(248, 113, 113, 0.15);
    border-color: var(--danger);
    color: var(--danger);
  }
  @keyframes pulse {
    0%, 100% { opacity: 1; }
    50% { opacity: 0.65; }
  }
  
  /* Status message footer */
  #status-bar {
    position: fixed;
    bottom: 1rem;
    right: 1.5rem;
    background: #0f121a;
    border: 1px solid var(--border);
    border-radius: 0.5rem;
    padding: 0.5rem 0.85rem;
    font-family: var(--font-mono);
    font-size: 0.75rem;
    color: var(--text-muted);
    box-shadow: 0 8px 24px rgba(0, 0, 0, 0.5);
    z-index: 100;
  }
</style>
</head>
<body>

<header>
  <div class="brand">LITHE AUDIO <span>//</span> ARCHITECTURE CONSOLE</div>
  <div class="status-pill">
    <span class="dot"></span>
    <span>WHOLE-HOME AUDIO ENGINE // AES67 AOIP // ARBITER ACTIVE</span>
  </div>
</header>

<section class="control-hub" aria-label="Global System Controls">
  <!-- Row 1: Real-Time Intercom & Power -->
  <div class="hub-row">
    <span class="hub-label">Voice Intercom</span>
    <button type="button" class="accent" onclick="startAES67Stream()">🎙️ Start Voice Intercom / Page (Ducks Music)</button>
    <button type="button" class="danger" onclick="groupSource('release')">End Intercom (Restore Music)</button>
    
    <div class="divider"></div>
    
    <span class="hub-label">Source</span>
    <select id="grp-source" aria-label="Group Source Selector">
      <option value="announcement">Voice Intercom / AES67 AoIP Stream</option>
      <option value="airplay">AirPlay 2</option>
      <option value="spotify">Spotify Connect</option>
      <option value="cast">Google Cast</option>
      <option value="bluetooth">Bluetooth</option>
      <option value="aux">Aux In (Analog)</option>
    </select>
    <button type="button" onclick="groupSource('select')">Join Group</button>

    <div class="divider"></div>

    <span class="hub-label">Power</span>
    <button type="button" class="danger" onclick="groupPower(false)">Standby All</button>
    <button type="button" onclick="groupPower(true)">Wake All</button>
  </div>

  <!-- Row 2: Priority Chimes & Siren Events -->
  <div class="hub-row">
    <span class="hub-label">Priority Audio</span>
    <select id="chime-select" aria-label="Chime Sound Selector"></select>
    <select id="priority-select" aria-label="Notification Priority">
      <option value="3">P3: Normal Chime (Auto-Ducks Music -18dB)</option>
      <option value="2">P2: High Alert / Warning</option>
      <option value="1">P1: Emergency Siren / Alarm</option>
    </select>
    <input type="text" id="audio-url-input" placeholder="Optional HA / App Audio URL (Overrides Stored)" style="width: 17rem;">
    <button type="button" class="accent" onclick="pushNotificationEvent()">🔔 Trigger Alert / Chime</button>
    <button type="button" class="danger" onclick="interruptAllChimes()">🛑 Dismiss Alert / Cancel Page</button>

    <div class="divider"></div>

    <span class="hub-label">Upload</span>
    <input type="file" id="sound-upload-file" accept=".wav,.mp3,.ogg" style="width: 12rem;">
    <button type="button" onclick="uploadSoundAsset()">Upload (Max 2MB)</button>
  </div>

  <!-- Operational Guide Helper Bar -->
  <div style="font-family: var(--font-mono); font-size: 0.68rem; color: var(--text-faint); padding-top: 0.25rem; border-top: 1px solid var(--border-subtle); display: flex; gap: 1.5rem; flex-wrap: wrap;">
    <span>🎙️ <b>Voice Intercom:</b> Broadcasts paging audio across selected rooms with automatic -18dB background ducking.</span>
    <span>🛑 <b>Dismiss / Cancel:</b> Immediately stops active sirens, repeating chimes, or pages and restores music.</span>
    <span>🎛️ <b>Dumb Speaker Mode:</b> Locks audio to red/white analog RCA input and silences wireless discovery.</span>
  </div>
</section>

<main id="rooms" class="grid" data-csrf="{{CSRF_TOKEN}}"></main>

<div id="status-bar">System ready</div>

<script>
const csrfToken = document.getElementById("rooms").dataset.csrf;
const roomPowerState = {};

function isFieldActive(setting) {
  if (setting === undefined || setting === null) return false;
  const v = (typeof setting === "object" && setting !== null && "reported" in setting) ? setting.reported : setting;
  return v === true || v === 1 || v === "true" || v === "1";
}

function setStatus(msg) {
  document.getElementById("status-bar").textContent = msg;
}

function selectedDevices() {
  return Array.from(document.querySelectorAll(".room-select:checked")).map(el => el.value);
}

async function postJSON(url, body) {
  const resp = await fetch(url, {
    method: "POST",
    headers: { "Content-Type": "application/json", "X-CSRF-Token": csrfToken },
    body: JSON.stringify(body)
  });
  const data = await resp.json();
  if (!resp.ok) {
    const reason = typeof data.error === "string" ? data.error : (data.error?.code || "Request failed");
    throw new Error(reason);
  }
  return data;
}

async function loadSounds() {
  try {
    const resp = await fetch("/api/sounds");
    const data = await resp.json();
    if (!resp.ok || !Array.isArray(data.sounds)) return;
    const sel = document.getElementById("chime-select");
    sel.replaceChildren();
    for (const snd of data.sounds) {
      const opt = document.createElement("option");
      opt.value = snd.name;
      opt.textContent = snd.name + " (" + Math.round(snd.size / 1024) + " KB)";
      sel.appendChild(opt);
    }
  } catch (_) {}
}

async function uploadSoundAsset() {
  const fileInput = document.getElementById("sound-upload-file");
  if (!fileInput.files || fileInput.files.length === 0) {
    setStatus("Please choose a sound file (.wav, .mp3, .ogg) under 2MB");
    return;
  }
  const file = fileInput.files[0];
  if (file.size > 2 * 1024 * 1024) {
    setStatus("File size exceeds 2 MiB limit (" + Math.round(file.size / 1024) + " KB)");
    return;
  }
  setStatus("Uploading " + file.name + " to speaker storage...");
  const formData = new FormData();
  formData.append("sound", file);

  try {
    const resp = await fetch("/api/sounds/upload", {
      method: "POST",
      headers: { "X-CSRF-Token": csrfToken },
      body: formData
    });
    const data = await resp.json();
    if (!resp.ok) throw new Error(data.error || "Upload failed");
    setStatus("Sound uploaded: " + data.saved + " (" + Math.round(data.size / 1024) + " KB)");
    fileInput.value = "";
    await loadSounds();
  } catch (err) {
    setStatus("Upload error: " + err.message);
  }
}

async function pushNotificationEvent() {
  const devices = selectedDevices();
  if (devices.length === 0) {
    setStatus("Select at least one room to receive notification chime");
    return;
  }
  const sound = document.getElementById("chime-select").value || "doorbell-dingdong.wav";
  const priority = parseInt(document.getElementById("priority-select").value || "3");
  const audioUrl = (document.getElementById("audio-url-input")?.value || "").trim();

  const payload = {
    sound: sound,
    priority: priority,
    devices: devices
  };
  if (audioUrl) {
    payload.audio_url = audioUrl;
  }

  setStatus("Pushing priority event (" + (audioUrl ? "custom URL" : sound) + ", P" + priority + ") to " + devices.length + " room(s)...");
  try {
    const data = await postJSON("/api/notify", payload);
    setStatus("Alert/Chime broadcast active (" + (data.resolved_audio || sound) + ") across " + data.results.length + " room(s)");
    await loadRooms();
  } catch (err) {
    setStatus("Notification push failed: " + err.message);
  }
}

async function interruptAllChimes() {
  const devices = selectedDevices();
  setStatus("Interrupting / overriding active audio...");
  try {
    const data = await postJSON("/api/notify/interrupt", devices.length ? { devices: devices } : { all: true });
    setStatus("Active audio interrupted across " + (data.results ? data.results.length : 0) + " room(s)");
    await loadRooms();
  } catch (err) {
    setStatus("Interrupt failed: " + err.message);
  }
}

async function interruptRoom(deviceId) {
  setStatus("Interrupting active stream on " + deviceId + "...");
  try {
    await postJSON("/api/rooms/" + encodeURIComponent(deviceId) + "/source", {
      id: "ui-int-" + crypto.randomUUID().slice(0, 8),
      operation: "release",
      wait: true
    });
    setStatus(deviceId + ": stream released");
    await loadRooms();
  } catch (err) {
    setStatus("Failed to interrupt " + deviceId + ": " + err.message);
  }
}

async function setRoomField(deviceId, field, value) {
  setStatus("Updating " + field + " on " + deviceId + "...");
  try {
    const reqId = "ui-" + field.slice(0, 4) + "-" + crypto.randomUUID().slice(0, 8);
    await postJSON("/api/rooms/" + encodeURIComponent(deviceId) + "/set", {
      id: reqId,
      field: field,
      value: value,
      wait: true
    });
    setStatus(deviceId + ": " + field + " updated");
    await loadRooms();
  } catch (err) {
    setStatus("Failed on " + deviceId + ": " + err.message);
  }
}

async function startAES67Stream() {
  const devices = selectedDevices();
  if (devices.length === 0) {
    setStatus("Select at least one room for AES67 stream");
    return;
  }
  setStatus("Starting AES67 AoIP stream across " + devices.length + " room(s)...");
  const body = {
    id_prefix: "ui-aes67-" + crypto.randomUUID().slice(0, 8),
    devices: devices,
    operation: "select",
    source: "announcement",
    session_id: "aes67-stream-" + crypto.randomUUID().slice(0, 6),
    takeover: true,
    wait: true
  };
  try {
    await postJSON("/api/group/source", body);
    await loadRooms();
    setStatus("AES67 AoIP Stream active: background music ducked across " + devices.length + " room(s)");
  } catch (err) {
    setStatus("AES67 stream failed: " + err.message);
  }
}

async function groupSource(operation) {
  const devices = selectedDevices();
  if (devices.length === 0) return;
  const body = { id_prefix: "ui-grp-" + crypto.randomUUID().slice(0, 8), devices, operation, wait: true };
  if (operation === "select") {
    body.source = document.getElementById("grp-source").value;
    body.session_id = "group-session-" + crypto.randomUUID().slice(0, 6);
    body.takeover = true;
  }
  setStatus("Sending group " + operation + "...");
  try {
    const data = await postJSON("/api/group/source", body);
    await loadRooms();
    setStatus("Group " + operation + " completed (" + data.results.length + " rooms)");
  } catch (err) {
    setStatus("Group operation error: " + err.message);
  }
}

async function toggleRoomPower(deviceId, powerOn) {
  setStatus((powerOn ? "Waking " : "Powering down ") + deviceId + "...");
  roomPowerState[deviceId] = powerOn;
  if (!powerOn) {
    try {
      await postJSON("/api/rooms/" + encodeURIComponent(deviceId) + "/source", {
        id: "ui-pwr-" + crypto.randomUUID().slice(0, 8),
        operation: "release",
        wait: true
      });
    } catch (_) {}
  }
  await loadRooms();
  setStatus(deviceId + " is now " + (powerOn ? "Active" : "in Standby"));
}

async function groupPower(powerOn) {
  const devices = selectedDevices();
  if (devices.length === 0) return;
  setStatus((powerOn ? "Waking " : "Powering down ") + devices.length + " rooms...");
  for (const dev of devices) {
    roomPowerState[dev] = powerOn;
    if (!powerOn) {
      try {
        await postJSON("/api/rooms/" + encodeURIComponent(dev) + "/source", {
          id: "ui-pwr-" + crypto.randomUUID().slice(0, 8),
          operation: "release",
          wait: true
        });
      } catch (_) {}
    }
  }
  await loadRooms();
  setStatus(devices.length + " rooms set to " + (powerOn ? "Active" : "Standby"));
}

async function loadRooms() {
  try {
    const resp = await fetch("/api/rooms", { headers: { "Accept": "application/json" } });
    const data = await resp.json();
    if (!resp.ok || !Array.isArray(data.rooms)) throw new Error("Rooms endpoint offline");
    
    const container = document.getElementById("rooms");
    container.replaceChildren();

    for (const room of data.rooms) {
      const isOff = roomPowerState[room.device_id] === false;
      const card = document.createElement("section");
      card.className = "card" + (isOff ? " standby" : "");

      // Top row: Checkbox, Name, Speaker Type Tag, Power Button
      const top = document.createElement("div");
      top.className = "card-top";

      const titleDiv = document.createElement("div");
      titleDiv.className = "card-title";
      const chk = document.createElement("input");
      chk.type = "checkbox";
      chk.className = "room-select";
      chk.value = room.device_id;
      chk.checked = !room.error && !isOff;
      chk.disabled = !!room.error;
      titleDiv.appendChild(chk);

      const nameEl = document.createElement("span");
      nameEl.className = "card-name";
      nameEl.textContent = room.name;
      titleDiv.appendChild(nameEl);

      const state = room.state;
      const currentOutput = state && state.settings.output ? state.settings.output.reported : 1;
      const isSingleMaster = currentOutput === 0 || currentOutput === 2;

      const tag = document.createElement("span");
      tag.className = "speaker-type-tag";
      tag.textContent = isSingleMaster ? "SINGLE MASTER" : "CEILING PAIR";
      titleDiv.appendChild(tag);

      top.appendChild(titleDiv);

      const pwrBtn = document.createElement("button");
      pwrBtn.type = "button";
      pwrBtn.className = isOff ? "danger" : "";
      pwrBtn.textContent = isOff ? "STANDBY" : "ACTIVE";
      pwrBtn.onclick = () => toggleRoomPower(room.device_id, isOff);
      top.appendChild(pwrBtn);
      card.appendChild(top);

      if (room.error || !room.state) {
        const errRow = document.createElement("div");
        errRow.className = "control-row";
        errRow.textContent = "Offline / Connection Error";
        card.appendChild(errRow);
      } else {
        // Prominent Stream Banner (Shows active status & non-destructive override button)
        const banner = document.createElement("div");
        const src = (state.source && state.source.reported) ? state.source.reported : "none";
        if (isOff) {
          banner.className = "stream-banner banner-idle";
          banner.innerHTML = "<span>⏸️ STANDBY // SLEEP MODE</span>";
        } else if (src === "announcement") {
          banner.className = "stream-banner banner-siren";
          banner.innerHTML = "<span>🚨 PRIORITY CHIME / SIREN ACTIVE</span><button type=\"button\" class=\"tiny-btn danger\" onclick=\"interruptRoom('" + room.device_id + "')\">Dismiss / Override</button>";
        } else if (src === "aux") {
          banner.className = "stream-banner banner-aux";
          banner.innerHTML = "<span>🎛️ DUMB SPEAKER ACTIVE (WIRED AUX LOCKED)</span><button type=\"button\" class=\"tiny-btn\" onclick=\"setRoomField('" + room.device_id + "', 'aux_available', 0)\">Exit Dumb Mode</button>";
        } else if (src === "airplay") {
          banner.className = "stream-banner banner-active";
          banner.innerHTML = "<span>📡 STREAMING VIA AIRPLAY 2</span><button type=\"button\" class=\"tiny-btn\" onclick=\"interruptRoom('" + room.device_id + "')\">Disconnect</button>";
        } else if (src === "cast") {
          banner.className = "stream-banner banner-active";
          banner.innerHTML = "<span>📺 STREAMING VIA GOOGLE CAST</span><button type=\"button\" class=\"tiny-btn\" onclick=\"interruptRoom('" + room.device_id + "')\">Disconnect</button>";
        } else if (src === "spotify") {
          banner.className = "stream-banner banner-active";
          banner.innerHTML = "<span>🟢 STREAMING VIA SPOTIFY CONNECT</span><button type=\"button\" class=\"tiny-btn\" onclick=\"interruptRoom('" + room.device_id + "')\">Disconnect</button>";
        } else if (src === "bluetooth") {
          banner.className = "stream-banner banner-active";
          banner.innerHTML = "<span>📶 STREAMING VIA BLUETOOTH</span><button type=\"button\" class=\"tiny-btn\" onclick=\"interruptRoom('" + room.device_id + "')\">Disconnect</button>";
        } else {
          banner.className = "stream-banner banner-idle";
          banner.innerHTML = "<span>🟢 READY // WIRELESS STANDBY</span>";
        }
        card.appendChild(banner);
        // Active Source Pill
        const srcRow = document.createElement("div");
        srcRow.className = "control-row";
        const srcLabel = document.createElement("span");
        srcLabel.className = "control-label";
        srcLabel.textContent = "Active Stream";
        srcRow.appendChild(srcLabel);

        const srcPill = document.createElement("span");
        srcPill.className = "status-pill";
        const dot = document.createElement("span");
        dot.className = "dot" + (isOff ? " warn" : "");
        srcPill.appendChild(dot);
        let srcTxt = isOff ? "STANDBY (MUTED)" : (state.source.reported === "none" ? "IDLE / READY" : state.source.reported.toUpperCase());
        if (state.source.reported === "announcement") {
          srcTxt = "AES67 AOIP (DUCKED MUSIC)";
        }
        srcPill.appendChild(document.createTextNode(srcTxt));
        srcRow.appendChild(srcPill);
        card.appendChild(srcRow);

        // Ceiling Stereo Matrix (Segmented Control)
        const stereoRow = document.createElement("div");
        stereoRow.className = "control-row";
        const stereoLabel = document.createElement("span");
        stereoLabel.className = "control-label";
        stereoLabel.textContent = "Ceiling Matrix";
        stereoRow.appendChild(stereoLabel);

        const seg = document.createElement("div");
        seg.className = "segmented";
        const modes = [
          { val: 0, label: "Mono" },
          { val: 1, label: "Stereo" },
          { val: 2, label: "Left" },
          { val: 3, label: "Right" }
        ];
        for (const m of modes) {
          const btn = document.createElement("button");
          btn.type = "button";
          btn.className = "seg-btn" + (currentOutput === m.val ? " active" : "");
          btn.textContent = m.label;
          btn.disabled = isOff;
          btn.onclick = () => setRoomField(room.device_id, "output", m.val);
          seg.appendChild(btn);
        }
        stereoRow.appendChild(seg);
        card.appendChild(stereoRow);

        // Stereo Balance Control
        const curBal = (state.settings.balance && typeof state.settings.balance.reported === "number") ? state.settings.balance.reported : 0;
        const balRow = document.createElement("div");
        balRow.className = "control-row";
        const balLabel = document.createElement("span");
        balLabel.className = "control-label";
        balLabel.textContent = isSingleMaster ? "Stereo Balance" : "Stereo Balance (Left / Right)";
        balRow.appendChild(balLabel);

        const balCtrl = document.createElement("div");
        balCtrl.className = "control-slider";
        const balRange = document.createElement("input");
        balRange.type = "range";
        balRange.min = "-6";
        balRange.max = "6";
        balRange.value = curBal;
        balRange.disabled = isOff;
        const balVal = document.createElement("span");
        balVal.className = "slider-val";
        function fmtBal(v) {
          if (v === 0) return "Center (0 dB)";
          return (v < 0 ? "L " + (-v) : "R +" + v) + " dB";
        }
        balVal.textContent = fmtBal(curBal);
        balRange.oninput = function() { balVal.textContent = fmtBal(parseInt(this.value)); };
        balRange.onchange = function() { setRoomField(room.device_id, "balance", parseInt(this.value)); };
        balCtrl.appendChild(balRange);
        balCtrl.appendChild(balVal);
        balRow.appendChild(balCtrl);
        card.appendChild(balRow);

        // EQ Presets Segmented Bar
        const presetRow = document.createElement("div");
        presetRow.className = "control-row";
        const pLabel = document.createElement("span");
        pLabel.className = "control-label";
        pLabel.textContent = "EQ Preset";
        presetRow.appendChild(pLabel);

        const pSeg = document.createElement("div");
        pSeg.className = "segmented";
        const curPreset = state.settings.preset_index ? state.settings.preset_index.reported : 0;
        const presets = [
          { idx: 0, label: "Normal" },
          { idx: 1, label: "Acoustic" },
          { idx: 2, label: "Jazz" },
          { idx: 3, label: "Pop" },
          { idx: 4, label: "Hip Hop" }
        ];
        for (const p of presets) {
          const pBtn = document.createElement("button");
          pBtn.type = "button";
          pBtn.className = "seg-btn" + (curPreset === p.idx ? " active" : "");
          pBtn.textContent = p.label;
          pBtn.disabled = isOff;
          pBtn.onclick = () => setRoomField(room.device_id, "preset_index", p.idx);
          pSeg.appendChild(pBtn);
        }
        presetRow.appendChild(pSeg);
        card.appendChild(presetRow);

        // EQ: Bass
        const bassRow = document.createElement("div");
        bassRow.className = "control-row";
        const bLabel = document.createElement("span");
        bLabel.className = "control-label";
        bLabel.textContent = "Bass";
        bassRow.appendChild(bLabel);

        const bCtrl = document.createElement("div");
        bCtrl.className = "control-slider";
        const bRange = document.createElement("input");
        bRange.type = "range";
        bRange.min = "-6";
        bRange.max = "6";
        const curBass = state.settings.bass ? state.settings.bass.reported : 0;
        bRange.value = curBass;
        bRange.disabled = isOff || curPreset !== 0;
        const bVal = document.createElement("span");
        bVal.className = "slider-val";
        bVal.textContent = (curBass > 0 ? "+" : "") + curBass + " dB";
        bRange.oninput = function() { bVal.textContent = (this.value > 0 ? "+" : "") + this.value + " dB"; };
        bRange.onchange = function() { setRoomField(room.device_id, "bass", parseInt(this.value)); };
        bCtrl.appendChild(bRange);
        bCtrl.appendChild(bVal);
        bassRow.appendChild(bCtrl);
        card.appendChild(bassRow);

        // EQ: Midrange
        const midRow = document.createElement("div");
        midRow.className = "control-row";
        const mdLabel = document.createElement("span");
        mdLabel.className = "control-label";
        mdLabel.textContent = "Midrange";
        midRow.appendChild(mdLabel);

        const mdCtrl = document.createElement("div");
        mdCtrl.className = "control-slider";
        const mdRange = document.createElement("input");
        mdRange.type = "range";
        mdRange.min = "-6";
        mdRange.max = "6";
        const curMid = state.settings.mid ? state.settings.mid.reported : 0;
        mdRange.value = curMid;
        mdRange.disabled = isOff || curPreset !== 0;
        const mdVal = document.createElement("span");
        mdVal.className = "slider-val";
        mdVal.textContent = (curMid > 0 ? "+" : "") + curMid + " dB";
        mdRange.oninput = function() { mdVal.textContent = (this.value > 0 ? "+" : "") + this.value + " dB"; };
        mdRange.onchange = function() { setRoomField(room.device_id, "mid", parseInt(this.value)); };
        mdCtrl.appendChild(mdRange);
        mdCtrl.appendChild(mdVal);
        midRow.appendChild(mdCtrl);
        card.appendChild(midRow);

        // EQ: Treble
        const trebRow = document.createElement("div");
        trebRow.className = "control-row";
        const tLabel = document.createElement("span");
        tLabel.className = "control-label";
        tLabel.textContent = "Treble";
        trebRow.appendChild(tLabel);

        const tCtrl = document.createElement("div");
        tCtrl.className = "control-slider";
        const tRange = document.createElement("input");
        tRange.type = "range";
        tRange.min = "-6";
        tRange.max = "6";
        const curTreb = state.settings.treble ? state.settings.treble.reported : 0;
        tRange.value = curTreb;
        tRange.disabled = isOff || curPreset !== 0;
        const tVal = document.createElement("span");
        tVal.className = "slider-val";
        tVal.textContent = (curTreb > 0 ? "+" : "") + curTreb + " dB";
        tRange.oninput = function() { tVal.textContent = (this.value > 0 ? "+" : "") + this.value + " dB"; };
        tRange.onchange = function() { setRoomField(room.device_id, "treble", parseInt(this.value)); };
        tCtrl.appendChild(tRange);
        tCtrl.appendChild(tVal);
        trebRow.appendChild(tCtrl);
        card.appendChild(trebRow);

        // Loudness / Night Mode Toggles
        const optRow = document.createElement("div");
        optRow.className = "control-row";
        const optLabel = document.createElement("span");
        optLabel.className = "control-label";
        optLabel.textContent = "DSP & Lighting";
        optRow.appendChild(optLabel);

        const optGroup = document.createElement("div");
        optGroup.style.display = "flex";
        optGroup.style.gap = "0.5rem";

        const curLoud = isFieldActive(state.settings.loudness);
        const loudBtn = document.createElement("button");
        loudBtn.type = "button";
        loudBtn.className = curLoud ? "accent" : "";
        loudBtn.textContent = "Loudness: " + (curLoud ? "ON" : "OFF");
        loudBtn.disabled = isOff;
        loudBtn.onclick = () => setRoomField(room.device_id, "loudness", !curLoud);
        optGroup.appendChild(loudBtn);

        const curNight = isFieldActive(state.settings.night_mode);
        const nightBtn = document.createElement("button");
        nightBtn.type = "button";
        nightBtn.className = curNight ? "accent" : "";
        nightBtn.textContent = "Night LEDs: " + (curNight ? "OFF" : "ON");
        nightBtn.disabled = isOff;
        nightBtn.onclick = () => setRoomField(room.device_id, "night_mode", !curNight);
        optGroup.appendChild(nightBtn);

        optRow.appendChild(optGroup);
        card.appendChild(optRow);

        // Receiver Modules & Privacy (AirPlay, Cast, BT, AUX Direct)
        const modRow = document.createElement("div");
        modRow.className = "control-row";
        const modLabel = document.createElement("span");
        modLabel.className = "control-label";
        modLabel.textContent = "Modules & Privacy";
        modRow.appendChild(modLabel);

        const modGroup = document.createElement("div");
        modGroup.style.display = "flex";
        modGroup.style.flexWrap = "wrap";
        modGroup.style.gap = "0.35rem";

        const curAp = isFieldActive(state.settings.airplay_available);
        const apBtn = document.createElement("button");
        apBtn.type = "button";
        apBtn.className = "tiny-btn" + (curAp ? " accent" : "");
        apBtn.textContent = "AirPlay: " + (curAp ? "ON" : "OFF");
        apBtn.disabled = isOff;
        apBtn.onclick = () => setRoomField(room.device_id, "airplay_available", !curAp);
        modGroup.appendChild(apBtn);

        const curCast = isFieldActive(state.settings.cast_available);
        const castBtn = document.createElement("button");
        castBtn.type = "button";
        castBtn.className = "tiny-btn" + (curCast ? " accent" : "");
        castBtn.textContent = "Cast: " + (curCast ? "ON" : "OFF");
        castBtn.disabled = isOff;
        castBtn.onclick = () => setRoomField(room.device_id, "cast_available", !curCast);
        modGroup.appendChild(castBtn);

        const curBT = isFieldActive(state.settings.bluetooth_available);
        const btBtn = document.createElement("button");
        btBtn.type = "button";
        btBtn.className = "tiny-btn" + (curBT ? " accent" : "");
        btBtn.textContent = "BT: " + (curBT ? "ON" : "OFF");
        btBtn.disabled = isOff;
        btBtn.onclick = () => setRoomField(room.device_id, "bluetooth_available", !curBT);
        modGroup.appendChild(btBtn);

        const curAux = isFieldActive(state.settings.aux_available);
        const auxBtn = document.createElement("button");
        auxBtn.type = "button";
        auxBtn.className = "tiny-btn" + (curAux ? " accent" : "");
        if (curAux) {
          auxBtn.style.borderColor = "#c084fc";
          auxBtn.style.color = "#e9d5ff";
          auxBtn.style.background = "rgba(168, 85, 247, 0.2)";
        }
        auxBtn.textContent = curAux ? "Dumb Spk: ON (AUX)" : "Dumb Spk: OFF";
        auxBtn.disabled = isOff;
        auxBtn.onclick = () => setRoomField(room.device_id, "aux_available", !curAux);
        modGroup.appendChild(auxBtn);

        modRow.appendChild(modGroup);
        card.appendChild(modRow);
      }

      container.appendChild(card);
    }
  } catch (err) {
    setStatus("Sync error: " + err.message);
  }
}

loadRooms();
loadSounds();
setInterval(loadRooms, 5000);
</script>
</body>
</html>
`
