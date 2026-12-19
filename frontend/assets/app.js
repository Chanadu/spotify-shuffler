const element = (id) => document.getElementById(id);
const setup = element("setup");
const picker = element("picker");
const playlistList = element("playlists");
const startButton = element("start-shuffle");
const modes = element("modes");
const methods = {
  fast: ["Fast shuffle original", "Backs up Spotify tracks and shuffles the original, including local files."],
  original: ["Shuffle by moving items", "Moves tracks one at a time. Keeps local files and dates added."],
  copy: ["Make shuffled copy", "Creates a private copy and leaves the original untouched. Local files aren’t supported."],
};
const copyLink = element("open-copy");
const cancelButton = element("cancel-shuffle");
const discardButton = element("discard-shuffle");
const shortcutButton = element("shortcut");
const shortcutDialog = element("shortcut-dialog");
const number = new Intl.NumberFormat(document.documentElement.lang);
const dateTime = new Intl.DateTimeFormat(document.documentElement.lang, {
  dateStyle: "medium",
  timeStyle: "medium",
});
const signOut = element("sign-out");
let jobKey;

let playlists = [];
let runningShuffle = null;
let activeShufflePath = null;
let makingShortcut = false;

function showMessage(id, message = "", isError = false) {
  const target = element(id);
  target.textContent = message;
  target.classList.toggle("is-error", isError);
  target.hidden = !message;
}

async function request(path, { body, headers = {}, signal } = {}) {
  const response = await fetch(path, body === undefined ? { signal } : {
    signal,
    method: "POST",
    headers: { "Content-Type": "application/json", ...headers },
    body: JSON.stringify(body),
  });
  if (response.status === 204) return;
  const data = await response.json().catch(() => null);
  if (!response.ok || !data) {
    const error = new Error(data?.error || "The server couldn’t complete the request. Try again.");
    error.code = data?.code;
    if (error.code === "spotify_quota_exceeded") {
      const retryAfter = Number(response.headers.get("Retry-After"));
      const retryAt = new Date(Date.now() + retryAfter * 1000);
      if (retryAfter > 0 && Number.isFinite(retryAt.getTime())) {
        error.message = `Spotify’s API quota is exhausted. Try again after ${dateTime.format(retryAt)}.`;
      }
    }
    throw error;
  }
  return data;
}

function showSetup(step, message = "") {
  const connecting = step === "sign-in" || step === "connect";
  const status = element("spotify-status");
  status.hidden = step === "loading";
  status.classList.add("is-disconnected");
  status.setAttribute("aria-label", "Spotify disconnected");
  picker.hidden = true;
  setup.hidden = false;
  element("setup-title").textContent = step === "connect" ? "Reconnect Spotify" : "Spotify Shuffler";
  element("setup-title").hidden = step === "loading" || step === "retry";
  element("loading").hidden = step !== "loading";
  element("setup-logo").hidden = !connecting;
  element("connect").hidden = !connecting;
  element("connect").textContent = step === "connect" ? "Reconnect with Spotify" : "Sign in with Spotify";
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
  const busy = runningShuffle !== null || makingShortcut;
  playlistList.disabled = busy;
  signOut.disabled = busy;
  const mode = modes.querySelector(":checked").value;
  element("actions").hidden = !selected && !runningShuffle && element("picker-message").hidden;
  element("selection").hidden = !selected;
  if (selected) {
    const row = playlistList.querySelector(":checked").closest(".playlist");
    const art = element("selected-cover");
    const src = row.querySelector(".cover").src;
    if (art.src !== src) art.src = src;
    element("selected-name").textContent = row.querySelector(".playlist-name").textContent;
    element("selected-count").textContent = row.querySelector(".track-count").textContent;
  }
  element("start-controls").hidden = !selected || runningShuffle !== null;
  modes.disabled = busy;
  startButton.disabled = !selected || tooShort || busy;
  shortcutButton.disabled = startButton.disabled;
  shortcutButton.hidden = runningShuffle !== null;
  element("start-label").textContent = methods[mode][0];
  element("method-hint").textContent = tooShort ? "Choose a playlist with at least two tracks." : methods[mode][1];
  shortcutButton.setAttribute("aria-busy", String(makingShortcut));
}

function showPlaylists(job) {
  const template = element("playlist-template");
  const defaultPlaylist = playlists.find(({ id }) => id === job?.playlistId)
    ?? playlists.find(({ track_count }) => track_count === null || track_count >= 2)
    ?? playlists[0];

  element("playlist-count").textContent = playlists.length === 1 ? "1 playlist" : `${number.format(playlists.length)} playlists`;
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
  playlistList.querySelector(":checked")?.closest(".playlist").scrollIntoView({ block: "nearest" });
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
  const controller = new AbortController();
  const { signal } = controller;
  const loading = element("loading");
  let checkingConnection = true;
  loading.textContent = "Checking your connection…";
  showSetup("loading");
  let timeout = setTimeout(() => controller.abort(), 25_000);
  try {
    const session = await request("api/session", { signal });
    element("connect").href = session.login_url;
    jobKey = `shuffle-job:${location.pathname}:${session.user_id ?? "legacy"}`;
    signOut.hidden = !session.signed_in;
    const accountName = session.display_name?.trim() || "";
    element("account-name").hidden = !session.signed_in || !accountName;
    element("account-name").textContent = accountName;
    if (!session.signed_in || !session.connected) {
      const message = location.hash === "#spotify-sign-in-retry"
        ? "Spotify sign-in expired or was interrupted. Try signing in again."
        : "";
      showSetup(session.signed_in ? "connect" : "sign-in", location.hash === "#spotify-access-denied"
        ? "Spotify denied access. Ask the app owner to add your Spotify email on the dashboard’s User Management page."
        : message);
      return;
    }

    checkingConnection = false;
    loading.textContent = "Loading playlists…";
    clearTimeout(timeout);
    timeout = setTimeout(() => controller.abort(), 25_000);
    ({ playlists } = await request("api/playlists", { signal }));
    const job = session.fast_job || savedJob();
    showPlaylists(job);
    if (job) runShuffle(() => job, job.mode);
  } catch (error) {
    showSetup("retry");
    if (!navigator.onLine) {
      showMessage("setup-message", "You’re offline. Reconnect to load your playlists and shuffle.", true);
    } else if (error instanceof TypeError && !signal.aborted) {
      showMessage("setup-message", "You may be offline or the Shuffler server is unavailable. Check your connection and retry.", true);
    } else if (signal.aborted) {
      showMessage("setup-message", checkingConnection
        ? "The connection check timed out."
        : "Spotify took too long to load your playlists.", true);
    } else {
      handleError(error, "setup-message");
    }
  } finally {
    clearTimeout(timeout);
  }
}

function showProgress(label, loaded, total, unit = "tracks") {
  element("progress").hidden = false;
  element("progress-label").textContent = label;
  const progress = element("shuffle-progress");
  const percent = total > 0 ? Math.min(100, Math.floor((loaded ?? 0) / total * 100)) : null;
  if (percent === null) progress.removeAttribute("value");
  else progress.value = percent;
  element("progress-percent").textContent = percent === null ? "" : `${percent}%`;
  element("progress-count").textContent = percent === null
    ? ""
    : `${number.format(loaded ?? 0)} of ${number.format(total)} ${unit}`;
}

async function watchShuffle(path, mode, syncTimer) {
  let connectionLost = false;
  while (true) {
    let update;
    try {
      update = await request(path);
    } catch (error) {
      if (!(error instanceof TypeError)) throw error;
      connectionLost = true;
      showMessage("picker-message", "Connection lost. Checking again automatically.");
      await new Promise((resolve) => setTimeout(resolve, 4000));
      continue;
    }

    syncTimer(update.started_at);
    if (connectionLost) {
      showMessage("picker-message");
      connectionLost = false;
    }
    const copy = mode === "copy";
    const terminal = update.stage === "done" || update.stage === "canceled" || update.stage === "error";
    if (terminal && update.recovery_pending) {
      discardButton.dataset.path = path;
      discardButton.hidden = false;
    }
    const playlistLinkId = copy ? update.copy_playlist_id : update.backup_playlist_id;
    if (terminal && /^[A-Za-z0-9]{22}$/.test(playlistLinkId)) {
      copyLink.href = `spotify:playlist:${playlistLinkId}`;
      element("open-web").href = `https://open.spotify.com/playlist/${playlistLinkId}`;
      copyLink.textContent = copy ? "Open copy in Spotify" : "Open backup in Spotify";
      copyLink.hidden = false;
    }
    switch (update.stage) {
      case "reading":
        showProgress("Preparing playlist…");
        break;
      case "reordering":
        showProgress("Reordering tracks", update.loaded, update.total, mode === "fast" ? "steps" : "tracks");
        break;
      case "copying":
        showProgress("Adding items to the copy", update.loaded, update.total);
        break;
      case "checking_backup":
        showProgress("Checking for a matching backup…");
        break;
      case "updating_backup":
        showProgress("Updating the existing backup…");
        break;
      case "backing_up":
        showProgress("Backing up Spotify items", update.loaded, update.total);
        break;
      case "verifying":
        showProgress("Verifying backup…");
        break;
      case "removing":
        showProgress("Removing backed-up tracks", update.loaded, update.total, "steps");
        break;
      case "writing":
        showProgress("Writing shuffled tracks", update.loaded, update.total, "steps");
        break;
      case "placing_local_files":
        showProgress("Placing local files", update.loaded, update.total, "steps");
        break;
      case "reconciling":
        showProgress("Checking the last Spotify change…");
        break;
      case "verifying_shuffle":
        showProgress("Verifying the shuffled playlist…");
        break;
      case "done": {
        const completedAt = Date.parse(update.completed_at);
        let message = copy ? "Your private shuffled copy is ready in Spotify." : "Your playlist order was updated in Spotify.";
        if (update.backup_reused) message += " Reused the matching backup.";
        if (update.backup_updated) message += " Updated the existing backup.";
        if (update.backup_cleanup_pending) message += " The previous backup may still be in your library.";
        showProgress(copy ? "Shuffled copy complete" : "Shuffle complete", update.loaded, update.total);
        showMessage("picker-message", Number.isFinite(completedAt)
          ? `${message} Completed ${dateTime.format(completedAt)}.`
          : message);
        return;
      }
      case "canceled":
        element("progress").hidden = true;
        showMessage("picker-message", update.error || (copy
          ? "Copy canceled. Any new playlist Spotify already created stays in your library."
          : "Shuffle canceled. Any moves Spotify already saved remain in the playlist."));
        return;
      case "error":
        if (!copyLink.hidden) {
          element("progress").hidden = true;
          showMessage("picker-message", update.error || "Spotify couldn’t finish the operation.", true);
          return;
        }
        throw Object.assign(new Error(update.error || "Spotify couldn’t finish the shuffle."), { code: update.code });
      default:
        throw new Error("The server returned an unknown shuffle status.");
    }
    await new Promise((resolve) => setTimeout(resolve, 1500));
  }
}

async function runShuffle(startJob, mode = "original") {
  runningShuffle = mode;
  element("actions").scrollTop = 0;
  const method = Array.from(modes.elements).find((input) => input.value === mode);
  if (method) method.checked = true;
  updateControls();
  copyLink.hidden = true;
  showMessage("picker-message");
  showProgress("Preparing playlist…");
  const elapsed = element("progress-elapsed");
  let startedAt = Date.now();
  const updateTimer = () => {
    const seconds = Math.max(0, Math.floor((Date.now() - startedAt) / 1000));
    const minutes = Math.floor(seconds / 60);
    elapsed.textContent = `Elapsed ${minutes}:${String(seconds % 60).padStart(2, "0")}`;
  };
  updateTimer();
  elapsed.hidden = false;
  const timer = setInterval(updateTimer, 1000);
  try {
    const job = await startJob();
    discardButton.hidden = true;
    const path = statusPath(job.path);
    saveJob(job);
    activeShufflePath = path;
    cancelButton.textContent = mode === "copy" ? "Cancel copy" : mode === "fast" ? "Pause shuffle" : "Cancel shuffle";
    cancelButton.disabled = false;
    cancelButton.hidden = false;
    await watchShuffle(path, mode, (serverStart) => {
      const timestamp = Date.parse(serverStart);
      if (Number.isFinite(timestamp)) {
        startedAt = timestamp;
        updateTimer();
      }
    });
  } catch (error) {
    element("progress").hidden = true;
    handleError(error, "picker-message");
  } finally {
    activeShufflePath = null;
    cancelButton.hidden = true;
    clearInterval(timer);
    elapsed.hidden = true;
    saveJob(null);
    runningShuffle = null;
    updateControls();
  }
}

signOut.addEventListener("click", async () => {
  signOut.disabled = true;
  try {
    await request("auth/logout", { body: {} });
    saveJob(null);
    history.replaceState(null, "", location.pathname);
    location.reload();
  } catch (error) {
    signOut.disabled = false;
    handleError(error, picker.hidden ? "setup-message" : "picker-message");
  }
});

element("retry").addEventListener("click", loadApp);
playlistList.addEventListener("change", () => {
  element("progress").hidden = true;
  copyLink.hidden = true;
  showMessage("picker-message");
  updateControls();
});

function startSelectedShuffle(mode) {
  const playlistId = selectedPlaylist().id;
  runShuffle(async () => {
    const path = mode === "original" ? "shuffle" : `shuffle/${mode}`;
    const result = await request(path, {
      body: { playlist_id: playlistId },
      headers: { Prefer: "respond-async" },
    });
    return { path: statusPath(result.status_url), playlistId, mode };
  }, mode);
}

element("selected-cover").addEventListener("error", (event) => {
  const art = event.currentTarget;
  if (art.getAttribute("src") !== "assets/record.webp") art.src = "assets/record.webp";
});
modes.addEventListener("change", () => {
  if (!element("progress").hidden) {
    element("progress").hidden = true;
    copyLink.hidden = true;
    showMessage("picker-message");
  }
  updateControls();
});
startButton.addEventListener("click", () => startSelectedShuffle(modes.querySelector(":checked").value));

cancelButton.addEventListener("click", async () => {
  const path = activeShufflePath;
  if (!path || cancelButton.disabled) return;
  cancelButton.disabled = true;
  cancelButton.textContent = runningShuffle === "fast" ? "Pausing…" : "Canceling…";
  try {
    await request(`${path}/cancel`, { body: {} });
  } catch (error) {
    if (activeShufflePath !== path) return;
    cancelButton.disabled = false;
    cancelButton.textContent = runningShuffle === "copy" ? "Cancel copy" : runningShuffle === "fast" ? "Pause shuffle" : "Cancel shuffle";
    showMessage("picker-message", error instanceof TypeError
      ? "Couldn’t reach the server to cancel the shuffle. Try again."
      : error.message, true);
  }
});

discardButton.addEventListener("click", async () => {
  if (!window.confirm("Clear the saved shuffle plan? Shuffler will check that the original still contains every item before clearing it.")) return;
  discardButton.disabled = true;
  try {
    await request(`${discardButton.dataset.path}/discard`, { body: {} });
    discardButton.hidden = true;
    showMessage("picker-message", "The paused shuffle was cleared.");
  } catch (error) {
    handleError(error, "picker-message");
  } finally {
    discardButton.disabled = false;
  }
});

shortcutButton.addEventListener("click", async () => {
  const playlist = selectedPlaylist();
  makingShortcut = true;
  updateControls();
  showMessage("picker-message");
  try {
    const shortcut = await request("api/shortcut", { body: { playlist_id: playlist.id } });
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

if ("serviceWorker" in navigator && window.isSecureContext) {
  navigator.serviceWorker.register("./sw.js").catch(error => {
    console.warn("Offline interface unavailable", error);
  });
}
loadApp();
