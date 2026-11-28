# VISION browser companion

A Manifest V3 extension for Chrome, Edge and Firefox (BUILD-PLAN Phase 7, ADR 0010).

- **Where to watch:** highlight a title on any page, right-click, choose *Where to watch “…” on VISION*. A small window lists streaming services, stores and open-web copies for your region.
- **This video:** open the toolbar popup on a video page. It says whether VISION has indexed it, searches inside its captions (clicking a result seeks the video), adds it to your queue, clips a note at the current time, and blocks or unblocks the site in your rules.

Search and “Where to watch” work without an account. Queue, notes and blocking need *Connect account*.

## Install (development)

1. Run the VISION server (see the main README). By default the companion talks to `http://127.0.0.1:18080`.
2. **Chrome or Edge:** open `chrome://extensions`, turn on *Developer mode*, choose *Load unpacked* and pick this `extension` folder.
   **Firefox:** open `about:debugging#/runtime/this-firefox`, choose *Load Temporary Add-on* and pick `manifest.json`.
3. Open the companion's settings, check the server address, and save. The browser asks to let the companion reach that address.
4. Choose *Connect account*. A VISION tab opens; sign in if needed and choose *Connect*.

## Privacy and permissions

| Permission | Why |
|---|---|
| `activeTab` | Read the current tab's address, and its video's playing time, only when you open the popup |
| `scripting` | Read or set the video's time in that tab, on request |
| `contextMenus` | The *Where to watch* menu entry |
| `storage` | The server address, your region and the connection token |
| Host access to your VISION server only | Requested at runtime for the one address you set |

The companion has no content scripts and no access to browsing history. It sends VISION only the text you highlight or the address of the tab you ask about. The connection is a revocable token (stored hashed on the server) that cannot export or delete your account. Disconnect it from the companion's settings or from *Workspace → Browser companion* on the VISION website.
