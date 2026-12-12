# Spotify Shuffler

A mobile-first web app for one Spotify account. Pick a playlist and shuffle its custom order in Spotify, or create an Apple Shortcut that shuffles it from your Home Screen.

## Run on the Pi

Use Go 1.24 or newer and a Spotify Premium account. Create a Spotify developer app and register the callback exactly as shown below. Forward `/spotify-shuffle/` on your existing Tailscale Funnel to this server, preserving the path prefix.

| Environment variable | Value |
| --- | --- |
| `SHUFFLE_BASE_URL` | `https://your-pi.your-tailnet.ts.net/spotify-shuffle` |
| `SPOTIFY_CLIENT_ID` | Developer app client ID |
| `SPOTIFY_CLIENT_SECRET` | Developer app client secret |
| `SHUFFLE_OWNER_KEY` | Generate a private random key with `openssl rand -hex 32` |
| `SHUFFLE_LISTEN` | Defaults to `127.0.0.1:8080` |
| `SHUFFLE_STATE_FILE` | Defaults to `shuffle-state.json`. Use a persistent directory writable by the service. |

The registered callback for this example is `https://your-pi.your-tailnet.ts.net/spotify-shuffle/auth/callback`. For local testing, use the exact loopback URL `http://127.0.0.1:8080` and register its `/auth/callback`.

From the repo root, run `cd backend`. With the environment set, run `go build .` and start `./spotify-shuffler`. The default state file is relative to the working directory. To reuse an existing state file, set `SHUFFLE_STATE_FILE` to its absolute path. The service saves the Spotify refresh token in that mode-0600 file and refreshes access automatically, including after a restart.

Reconnect Spotify once if you authorized an earlier version so Spotify grants the current playlist editing scopes. Regenerate any shortcuts created by the earlier version. Spotify refresh tokens expire after 180 days, at which point Spotify asks for consent again. [Spotify refresh tokens](https://developer.spotify.com/personal/documentation/web-api/concepts/refresh-tokens)

For a direct Funnel mount, include the path on both the mount and the local target. Tailscale strips the mount prefix before proxying. [Tailscale Funnel CLI](https://tailscale.com/docs/reference/tailscale-cli/funnel)

```sh
tailscale funnel --bg --set-path=/spotify-shuffle http://127.0.0.1:8080/spotify-shuffle
```

## API

Paths are relative to `SHUFFLE_BASE_URL`. POST requests take JSON.

| Method and path | Use |
| --- | --- |
| `POST /api/session` | Send `{"owner_key":"..."}` to set a 30-day owner session cookie. |
| `GET /api/session` | Read `signed_in` and `connected`. |
| `GET /auth/login` | Navigate here with the owner cookie to connect Spotify. The callback returns to the base URL. |
| `GET /api/playlists` | With the owner cookie, list playlist IDs, names, cover URLs, and item counts. |
| `POST /api/shortcut` | With the owner cookie, send `{"playlist_id":"..."}` to get the shuffle URL, HTTP method, and headers. |
| `POST /shuffle` | Send `{"playlist_id":"..."}` with the owner cookie or the playlist-specific Authorization header. |
| `GET /shuffle/status/{job}` | Read the latest background shuffle's progress using the same authorization as its POST. |

For Apple Shortcuts, use **Get Contents of URL** with the returned URL and POST method. Set `Authorization` to the returned value, including `Bearer`, and `Prefer` to `respond-async`. Set the JSON request body to include the `playlist_id` field. The Pi returns HTTP 202 and a status URL, then continues the shuffle after the shortcut exits. Rotating the owner key invalidates existing browser sessions and shortcuts.

A browser can send `Accept: application/x-ndjson` to `POST /shuffle` for progress. Read one JSON object per line. The `reading` stage gets the playlist's size and current version. The `reordering` stage reports the number of positions settled in `loaded` and the playlist size in `total`. The terminal stage is `done` or `error`. An error after streaming begins arrives in the stream. A request with neither header returns a single JSON result when the shuffle finishes.

The service moves entries in the original playlist by position, preserving duplicate entries, unavailable items, and local files. Spotify processes one move per request, so large playlists can take several minutes. Spotify saves each move as it succeeds. If a shuffle is interrupted, the moves already saved remain applied. Choose a playlist you can edit and let the shuffle finish before changing its order in Spotify. [Spotify playlist reordering](https://developer.spotify.com/personal/documentation/web-api/reference/reorder-or-replace-playlists-items)

Open `SHUFFLE_BASE_URL` in your browser, enter your owner key, and connect Spotify. The Go binary embeds the HTML, CSS, JavaScript, and images from the top-level `frontend/` directory. Keep `frontend/` alongside `backend/` when building from source. After editing the frontend, rebuild the binary or restart `go run .` from `backend/`.
