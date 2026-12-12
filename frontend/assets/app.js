const element = (id) => document.getElementById(id);
const setup = element("setup");
const picker = element("picker");
const playlistList = element("playlists");
const shuffleButton = element("shuffle");
const shortcutButton = element("shortcut");
const shortcutDialog = element("shortcut-dialog");
const number = new Intl.NumberFormat(document.documentElement.lang);
const jobKey = `shuffle-job:${location.pathname}`;

let playlists = [];
let shuffling = false;
let makingShortcut = false;

function showMessage(id, message = "", isError = false) {
  const target = element(id);
  target.textContent = message;
  target.classList.toggle("is-error", isError);
  target.hidden = !message;
}

async function request(path, body, headers = {}) {
  const response = await fetch(path, body === undefined ? {} : {
    method: "POST",
    headers: { "Content-Type": "application/json", ...headers },
    body: JSON.stringify(body),
  });
  if (response.status === 204) return;
  const data = await response.json().catch(() => null);
  if (!response.ok || !data) {
    const error = new Error(data?.error || "The server couldn’t complete the request. Try again.");
    error.code = data?.code;
    throw error;
  }
  return data;
}

function showSetup(step, message = "") {
  const connecting = step === "connect";
  const status = element("spotify-status");
  status.hidden = step === "loading";
  status.classList.add("is-disconnected");
  status.setAttribute("aria-label", "Spotify disconnected");
  picker.hidden = true;
  setup.hidden = false;
  element("setup-title").textContent = step === "sign-in" ? "Owner sign in" : "Connect Spotify";
  element("setup-title").hidden = step === "loading" || step === "retry";
  element("loading").hidden = step !== "loading";
  element("setup-logo").hidden = !connecting;
  element("sign-in").hidden = step !== "sign-in";
  element("connect").hidden = !connecting;
  element("retry").hidden = step !== "retry";
  showMessage("setup-message", message, true);
}

function selectedPlaylist() {
  const id = playlistList.querySelector(":checked")?.value;
  return playlists.find((playlist) => playlist.id === id);
}

function updateControls() {
  const selected = selectedPlaylist();
  const tooShort = selected?.track_count != null && selected.track_count < 2;
  playlistList.disabled = shuffling || makingShortcut;
  shuffleButton.disabled = !selected || tooShort || shuffling || makingShortcut;
  shortcutButton.disabled = !selected || tooShort || shuffling || makingShortcut;
  shuffleButton.textContent = shuffling ? "Shuffling…" : "Shuffle";
  shuffleButton.setAttribute("aria-busy", String(shuffling));
  shortcutButton.setAttribute("aria-busy", String(makingShortcut));
}

function showPlaylists(job) {
  const template = element("playlist-template");
  const defaultPlaylist = playlists.find(({ id }) => id === job?.playlistId)
    ?? playlists.find(({ track_count }) => track_count === null || track_count >= 2)
    ?? playlists[0];

  playlistList.replaceChildren();
  for (const playlist of playlists) {
    const row = template.content.cloneNode(true);
    const radio = row.querySelector("input");
    radio.value = playlist.id;
    radio.checked = playlist === defaultPlaylist;
    row.querySelector(".playlist-name").textContent = playlist.name || "Untitled playlist";
    if (playlist.track_count != null) {
      const unit = playlist.track_count === 1 ? "track" : "tracks";
      row.querySelector(".track-count").textContent = `${number.format(playlist.track_count)} ${unit}`;
    }
    if (playlist.image_url) {
      const cover = row.querySelector(".cover");
      const fallback = cover.src;
      cover.addEventListener("error", () => { cover.src = fallback; }, { once: true });
      cover.src = playlist.image_url;
    }
    playlistList.append(row);
  }

  const status = element("spotify-status");
  status.hidden = false;
  status.classList.remove("is-disconnected");
  status.setAttribute("aria-label", "Spotify connected");
  setup.hidden = true;
  picker.hidden = false;
  playlistList.hidden = playlists.length === 0;
  element("empty").hidden = playlists.length > 0;
  updateControls();
}

function savedJob() {
  try {
    return JSON.parse(sessionStorage.getItem(jobKey));
  } catch {
    return null;
  }
}

function saveJob(job) {
  try {
    if (job) sessionStorage.setItem(jobKey, JSON.stringify(job));
    else sessionStorage.removeItem(jobKey);
  } catch {
    // Some browser modes block storage. Polling still works until the page closes.
  }
}

function statusPath(url) {
  const path = new URL(url, document.baseURI).pathname;
  const prefix = new URL("shuffle/status/", document.baseURI).pathname;
  if (!path.startsWith(prefix) || !/^[A-Za-z0-9]+$/.test(path.slice(prefix.length))) {
    throw new Error("The server returned an invalid shuffle status link.");
  }
  return path;
}

function handleError(error, messageId) {
  if (error.code === "spotify_disconnected") {
    showSetup("connect", error.message);
  } else if (error.code === "owner_required" || error.code === "unauthorized") {
    showSetup("sign-in", error.message);
  } else {
    showMessage(messageId, error instanceof TypeError ? "Couldn’t reach the server. Try again." : error.message, true);
  }
}

async function loadApp() {
  showSetup("loading");
  try {
    const session = await request("api/session");
    if (!session.signed_in || !session.connected) {
      showSetup(session.signed_in ? "connect" : "sign-in");
      return;
    }

    ({ playlists } = await request("api/playlists"));
    const job = savedJob();
    showPlaylists(job);
    if (job) runShuffle(() => job);
  } catch (error) {
    showSetup("retry");
    handleError(error, "setup-message");
  }
}

function showProgress(label, loaded, total) {
  element("progress").hidden = false;
  element("progress-label").textContent = label;
  const progress = element("shuffle-progress");
  const percent = total > 0 ? Math.floor(loaded / total * 100) : null;
  if (percent === null) progress.removeAttribute("value");
  else progress.value = percent;
  element("progress-percent").textContent = percent === null ? "" : `${percent}%`;
  element("progress-count").textContent = percent === null
    ? ""
    : `${number.format(loaded)} of ${number.format(total)} tracks`;
}

async function watchShuffle(path) {
  while (true) {
    let update;
    try {
      update = await request(path);
    } catch (error) {
      if (!(error instanceof TypeError)) throw error;
      showMessage("picker-message", "Connection lost. Checking again automatically.");
      await new Promise((resolve) => setTimeout(resolve, 4000));
      continue;
    }

    showMessage("picker-message");
    switch (update.stage) {
      case "reading":
        showProgress("Preparing playlist…");
        break;
      case "reordering":
        showProgress("Reordering tracks", update.loaded, update.total);
        break;
      case "done":
        showProgress("Shuffle complete", update.loaded, update.total);
        showMessage("picker-message", "Your playlist order was updated in Spotify.");
        return;
      case "error":
        throw Object.assign(new Error(update.error || "Spotify couldn’t finish the shuffle."), { code: update.code });
      default:
        throw new Error("The server returned an unknown shuffle status.");
    }
    await new Promise((resolve) => setTimeout(resolve, 1500));
  }
}

async function runShuffle(startJob) {
  shuffling = true;
  updateControls();
  showMessage("picker-message");
  showProgress("Preparing playlist…");
  try {
    const job = await startJob();
    const path = statusPath(job.path);
    saveJob(job);
    await watchShuffle(path);
  } catch (error) {
    element("progress").hidden = true;
    handleError(error, "picker-message");
  } finally {
    saveJob(null);
    shuffling = false;
    updateControls();
  }
}

const signIn = element("sign-in");
signIn.addEventListener("submit", async (event) => {
  event.preventDefault();
  const submit = signIn.querySelector("button");
  const key = element("owner-key");
  submit.disabled = true;
  showMessage("setup-message");
  try {
    await request("api/session", { owner_key: key.value });
    key.value = "";
    await loadApp();
  } catch (error) {
    handleError(error, "setup-message");
    key.focus();
  } finally {
    submit.disabled = false;
  }
});

element("retry").addEventListener("click", loadApp);
playlistList.addEventListener("change", () => {
  element("progress").hidden = true;
  showMessage("picker-message");
  updateControls();
});

shuffleButton.addEventListener("click", () => {
  const playlistId = selectedPlaylist().id;
  runShuffle(async () => {
    const result = await request("shuffle", { playlist_id: playlistId }, { Prefer: "respond-async" });
    return { path: statusPath(result.status_url), playlistId };
  });
});

shortcutButton.addEventListener("click", async () => {
  const playlist = selectedPlaylist();
  makingShortcut = true;
  updateControls();
  showMessage("picker-message");
  try {
    const shortcut = await request("api/shortcut", { playlist_id: playlist.id });
    element("shortcut-playlist").textContent = playlist.name;
    element("shortcut-url").value = shortcut.url;
    element("shortcut-authorization").value = shortcut.authorization;
    element("shortcut-playlist-id").value = shortcut.playlist_id;
    showMessage("copy-message");
    makingShortcut = false;
    updateControls();
    shortcutDialog.showModal();
  } catch (error) {
    handleError(error, "picker-message");
  } finally {
    makingShortcut = false;
    updateControls();
  }
});

shortcutDialog.addEventListener("click", async (event) => {
  const field = event.target.dataset.copy;
  if (!field) return;
  const input = element(field);
  try {
    await navigator.clipboard.writeText(input.value);
    showMessage("copy-message", "Copied.");
  } catch {
    input.focus();
    input.select();
    showMessage("copy-message", "Text selected. Use your device’s Copy command.");
  }
});

shortcutDialog.addEventListener("close", () => {
  element("shortcut-authorization").value = "";
  shortcutButton.focus();
});

loadApp();
