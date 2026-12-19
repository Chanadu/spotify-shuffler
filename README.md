# Spotify Shuffler

Sign in with your own Spotify account to shuffle playlists you own. Pick a playlist and shuffle its custom order in Spotify, or create an Apple Shortcut that shuffles it from your Home Screen.

Choose **Make shuffled copy** to save a shuffled version as a new private playlist. Spotify accepts up to 100 items per add request. If the source contains local files or items Spotify reports as unavailable, the app reports the problem before creating the copy. If the job stops after creation, the new playlist may be incomplete. [Spotify playlist items](https://developer.spotify.com/personal/documentation/web-api/reference/add-items-to-playlist)

**Fast shuffle original** runs in the background after one click. It reuses an owned backup when Spotify tracks and episodes match by URI and duplicate count. Shuffler requests private when creating a backup and accepts the visibility Spotify applies. Backup order can differ. If the inventory changes, Shuffler compares the calls needed for a guarded update and a replacement. It verifies a replacement before removing an unambiguous predecessor from your Spotify library.

Shuffler picks one random order for every source entry, including local files. It compares moving existing ranges with batching Spotify items around local files or moving the local entries afterward. For up to 25 local entries, it also considers moving a group together before adding batches and uses that plan only if it saves requests. Local entries stay in the original throughout. When Spotify returns an entry that cannot be identified for batch editing, Shuffler uses positional moves. A local-only playlist also uses positional moves. [Spotify playlist snapshots and local files](https://developer.spotify.com/personal/documentation/web-api/concepts/playlists)

Avoid editing the playlist during **Fast shuffle original**. Shuffler uses the playlist loaded before backup preparation and applies batches and positional moves without rereading the playlist before each write. A missed change or outside edit can shift positions and cause a move to select the wrong entry. Shuffler checks the complete order at the end using only item pages. It retries mismatches with version checks and pauses if the order still differs. An edit during the final read can escape detection. It also checks the saved order before resuming an interrupted shuffle.

The server caches verified inventories by snapshot ID. It saves the target order and checkpoints before playlist writes, then checks Spotify's saved state before resuming a write with an uncertain result. After a server restart, an active job resumes when it can establish what Spotify applied. A paused job can resume through **Fast shuffle original**. **Clear paused shuffle** discards the saved plan once the source still contains every original item. The website shows the current step and reports completion after verifying the saved order.

Keep the source and backup untouched while the job runs. Spotify records new dates for re-added items. If recovery needs your input, open the linked Spotify backup for missing Spotify tracks. The backup contains Spotify tracks and episodes. Local entries remain in the original playlist.

## Install on iPhone

Both versions use the same running Shuffler server. Deploy the updated server to pick up changes to the embedded web app. The Spotify client secret stays on the server.

- **Home Screen web app** — Open the server in Safari, tap Share, then Add to Home Screen. Enable Open as Web App if prompted. The web app caches only its public interface. Sign-in, playlist loading and shuffling require a connection. The separate Apple Shortcut runs a shuffle directly.
- **SideStore** — [Download Shuffle.ipa](https://github.com/Chanadu/spotify-shuffler/releases/download/ios-preview/Shuffle.ipa) and import it into SideStore on iOS 16 or newer for signing and installation. The app opens the Pi server automatically and uses its own sign-in session. Pull down to reload. To use another server, change `serverURL` in `deploy/ios/PlaylistShortcuts.swift` and rebuild the IPA.

For native sign-in, register `com.chanadu.spotifyshuffler://spotify-login-callback` alongside the HTTPS callback in the Spotify Developer Dashboard. Deploy the updated backend before testing. Tap **Sign in with Spotify** to authorize in Spotify and return to Shuffle. The [Spotify iOS SDK](https://github.com/spotify/ios-sdk/blob/v5.0.1/docs/auth.md) uses system web authentication if Spotify is absent. Older servers return 404 for `GET /auth/ios`, so the IPA keeps using web sign-in until the server is updated.

The SDK uses PKCE. The app sends the refresh token to the configured server over HTTPS. The server verifies the grant with Spotify, checks the profile, and returns a session cookie. Only that cookie enters the web view. The server stores the refresh method alongside each account's token.

The copy and backup links request the Spotify app. On the web, choose **Open in browser** if the Spotify app is unavailable. The iPhone client also recognizes older Spotify playlist website links and tries the app first.

Every push to `main` builds the Swift client on macOS. Successful builds update the [iOS preview release](https://github.com/Chanadu/spotify-shuffler/releases/tag/ios-preview) at the same download URL. The workflow also keeps the ad hoc signed device build as an Actions artifact. No Apple signing credentials are stored in the repository.

### Shuffle a playlist from Shortcuts or Siri

In the IPA, select a playlist and tap the share icon beside its name. Tap **Add to Shortcuts**, then open Shortcuts from the sheet. The **Shuffle Playlist** action uses Move to reorder the original on the server. Playback stays unchanged.

On iOS 17 or newer, Shortcuts shows track progress while the action runs. For long playlists the action returns the last known count before iOS ends its background time. The server keeps going even if you stop the shortcut. Use **Check Shuffle Progress** for the latest count or final result without starting another shuffle. This action checks the most recent shortcut run from this device. Starting a different shuffle on the same account can replace the previous status.

For a Home Screen icon, create a shortcut with that action, choose the saved playlist, then use **Details** and **Add to Home Screen**. Each icon can use a different playlist. You can also say “Reorder Road Trip with Shuffle” for a saved playlist called Road Trip.

Each playlist key stays in the device Keychain and works after sign-out. Unlock the phone to run the action. To remove local access, select the playlist again, tap the share icon and choose **Remove from Shortcuts**. This leaves any Home Screen icons in place. The browser still shows the manual setup steps.

## Invite other listeners

Each person signs in with Spotify. The picker lists only playlists they own and hides backups. The server checks ownership again when reading a playlist to shuffle. Browser sessions, shortcut credentials, shuffle jobs, recovery data and backups are separate for each account. One person can shuffle while another is running a job.

Spotify controls who can use your app. On the [Personal tier](https://developer.spotify.com/personal/documentation/web-api/concepts/user-management), the app owner can add up to five other users in the [Developer Dashboard](https://developer.spotify.com/dashboard) under **User Management**. Add each person's name and Spotify account email. Spotify can allow sign-in but deny API access if the account is missing from this list. Wider access requires [Business access](https://developer.spotify.com/business/documentation/web-api/concepts/access-tiers).

Use **Sign out** to clear this browser’s session. To switch accounts, choose the other account on Spotify’s sign-in page. Sign-out keeps saved shortcuts and server credentials working. To revoke the app’s access, remove it from your Spotify account’s connected apps. Only use a Shuffler server you trust with your Spotify authorization.

## Run on the Pi

Use Go 1.24 or newer and a Spotify Premium account. Create a Spotify developer app and register the callback exactly as shown below. Forward `/spotify-shuffle/` on your existing Tailscale Funnel to this server, preserving the path prefix.

| Environment variable | Value |
| --- | --- |
| `SHUFFLE_BASE_URL` | `https://your-pi.your-tailnet.ts.net/spotify-shuffle` |
| `SPOTIFY_CLIENT_ID` | Developer app client ID |
| `SPOTIFY_CLIENT_SECRET` | Developer app client secret |
| `SHUFFLE_OWNER_KEY` | Server secret used to sign browser sessions and shortcuts. Keep the existing value when upgrading. For a new installation, generate it with `openssl rand -hex 32`. |
| `SHUFFLE_LISTEN` | Defaults to `127.0.0.1:8080` |
| `SHUFFLE_STATE_FILE` | Defaults to `shuffle-state.json`. Use a persistent directory writable by the service. |

The registered callback for this example is `https://your-pi.your-tailnet.ts.net/spotify-shuffle/auth/callback`. For local testing, use the exact loopback URL `http://127.0.0.1:8080` and register its `/auth/callback`.

From the repo root, run `cd backend`. With the environment set, run `go build .` and start `./spotify-shuffler`. The default state file is relative to the working directory. To reuse an existing state file, set `SHUFFLE_STATE_FILE` to its absolute path. Keep the original state and its `.fast-shuffle.json` file in place during upgrades. New accounts use private files under `<SHUFFLE_STATE_FILE>.accounts/`, with one refresh token file and a separate shuffle checkpoint file per account. Keep that directory on persistent storage and out of Git. Back up these files securely.

The old `SPOTIFY_OWNER_ACCOUNT_ID` setting is ignored. Keep the same `SHUFFLE_OWNER_KEY` for all users on this server. Existing sessions and shortcuts for the original account remain valid. A new installation needs no preconfigured account ID.

For a direct Funnel mount, include the path on both the mount and the local target. Tailscale strips the mount prefix before proxying. [Tailscale Funnel CLI](https://tailscale.com/docs/reference/tailscale-cli/funnel)

```sh
tailscale funnel --bg --set-path=/spotify-shuffle http://127.0.0.1:8080/spotify-shuffle
```

## API

Paths are relative to `SHUFFLE_BASE_URL`. POST requests take JSON.

| Method and path | Use |
| --- | --- |
| `GET /api/session` | Read `signed_in`, `connected`, and the canonical Spotify sign-in URL in `login_url`. |
| `GET /auth/login` | Sign in with Spotify. The callback sets a 30-day session cookie and returns to the base URL. |
| `POST /auth/logout` | Send `{}` to clear this browser’s session. |
| `GET /api/playlists` | With the signed-in user’s cookie, list playlist IDs, names, cover URLs, and item counts. |
| `POST /api/shortcut` | With the signed-in user’s cookie, send `{"playlist_id":"..."}` to get the shuffle URL, HTTP method, and headers. |
| `POST /shuffle` | Send `{"playlist_id":"..."}` with the signed-in user’s cookie or the playlist-specific Authorization header. |
| `POST /shuffle/fast` | With the signed-in user’s cookie, send `{"playlist_id":"..."}` to back up and batch-shuffle the original in the background. Status includes the backup link, reuse or update flags, and whether a checkpoint is waiting for recovery. |
| `POST /shuffle/copy` | With the signed-in user’s cookie, send `{"playlist_id":"..."}` to make a private shuffled copy in the background. The status includes `copy_playlist_id` once Spotify creates the copy. |
| `GET /shuffle/status/{job}` | Read the latest background shuffle's progress using the same authorization as its POST. |
| `POST /shuffle/status/{job}/cancel` | Request cancellation of the latest background shuffle using the same authorization. A fast shuffle pauses and retains its checkpoint. |
| `POST /shuffle/status/{job}/discard` | With the signed-in user’s cookie, clear a paused fast-shuffle checkpoint after confirming the original still contains its items. |

For Apple Shortcuts, use **Get Contents of URL** with the returned URL and POST method. Set `Authorization` to the returned value, including `Bearer`, and `Prefer` to `respond-async`. Set the JSON request body to include the `playlist_id` field. The Pi returns HTTP 202 and a status URL, then continues the shuffle after the shortcut exits. Rotating the owner key invalidates existing browser sessions and shortcuts.

A browser can send `Accept: application/x-ndjson` to `POST /shuffle` for progress. Read one JSON object per line. The `reading` stage gets the playlist's size and current version. The `reordering` stage reports the number of positions settled in `loaded` and the playlist size in `total`. The terminal stage is `done` or `error`. An error after streaming begins arrives in the stream. A request with neither header returns a single JSON result when the shuffle finishes.

`POST /shuffle` moves entries in the original playlist by position, preserving duplicate entries, unavailable items, and local files. Spotify processes one move per request, so large playlists can take several minutes. Spotify saves each move as it succeeds. If a shuffle is interrupted, the moves already saved remain applied. Choose a playlist you can edit and let the shuffle finish before changing its order in Spotify. [Spotify playlist reordering](https://developer.spotify.com/personal/documentation/web-api/reference/reorder-or-replace-playlists-items)

Open `SHUFFLE_BASE_URL` in your browser and choose **Sign in with Spotify**. The Go binary embeds the HTML, CSS, JavaScript, and images from the top-level `frontend/` directory. Keep `frontend/` alongside `backend/` when building from source. After editing the frontend, rebuild the binary or restart `go run .` from `backend/`.
