# Protocol: among-us

## Platforms

Among Us ships on Switch, PlayStation 4/5, Xbox One/Series, PC (Steam, Epic, Microsoft Store,
itch.io) and mobile, and its rooms are cross-play. This service is platform-neutral: one Impostor,
one set of room codes, one public game list. A console differs only in how its player proves who
they are and in the platform record it sends inside the game protocol, and that identity is
handled in exactly one place: the EOS Connect login in
[`platforms/switch/games/eos`](../../eos) (`POST /auth/v1/oauth/token`, `external_auth`). Each platform's
credential type becomes one more case there, and every later service (`backend.innersloth.com`,
this matchmaker, Impostor) only ever sees the EOS product user id (PUID) that the login mints.

What every platform's client does, in order: EOS SDK config and client token at
`api.epicgames.dev`, then EOS Connect login with the platform's own credential, then Innersloth's
account backend at `backend.innersloth.com` (friend code, friends, blocks, lobby invites), then
this matchmaker (`POST /api/user` with `{Puid, Username, ClientVersion, Language}`, then
`/api/games`), then Hazel over UDP to the address the matchmaker names. In the Hazel hello the
client sends its platform record: a tag (Impostor's `Platforms`), a display name, and for Xbox a
64-bit XUID and for PlayStation a 64-bit PSN account id.

| Platform | Platform tag | Connect credential (`external_auth_type`) | Redirect on OpenPak | Status |
| --- | --- | --- | --- | --- |
| Switch | `Switch` (8) | `nintendo_nsa_id_token`, measured; OpenPak mints the NSA id_token (nx-baas) and eosd verifies it | DNS + CA via the signed ceiling: `.among.us`, `.epicgames.dev`, `.innersloth.com` (all in it) | Harbor 2026-12-16 confirmed sign-in and private hosting with the matching OpenPak overlay. |
| PlayStation 4/5 | `Playstation` (10), PSN account id | `psn_id_token` (EOS SDK naming; not measured) | none: OpenPak has no PS4/PS5 network (PS3 only) | Blocked on a PS4/PS5 redirect; needs an OpenPak PSN identity that mints the id_token, then one eosd case |
| Xbox One/Series | `Xbox` (9), XUID | `xbl_xsts_token` (EOS SDK naming; not measured) | none: OpenPak's Xbox work covers the original Xbox and the 360 | Blocked on an Xbox One/Series redirect; needs an XSTS issuer, then one eosd case |
| PC (Steam, Epic, Microsoft Store, itch.io) | `StandaloneSteamPC` (2), `StandaloneEpicPC` (1), `StandaloneWin10` (4), `StandaloneItch` (5); `StandaloneMac` (3) | Steam ticket, Epic id token, Xbox (Microsoft Store) or device id | not redirected. A PC client given an Impostor region file still signs in to Innersloth's real EOS and backend, and could reach this matchmaker only if it were published under an OpenPak hostname (it is not today) | Out of scope to redirect; same protocol, so useful as a test client |
| Mobile | `IPhone` (6), `Android` (7) | Apple / Google id token or device id | not redirected (same as PC) | Out of scope to redirect |

Rules that hold for every platform:

- Cross-play is Impostor's: every platform shares one `CompatibilityManager` version group and the
  in-game cross-play filter. Nothing here filters by platform.
- The PUID is derived per account, not per console (eosd: HMAC of the deployment and the account),
  so a player keeps one friend code everywhere. When a second platform arrives, it maps to the
  same OpenPak account and therefore to the same PUID, which is what makes cross-platform
  friends work.
- Purchases have one seam too, in eosd's `user/validate-receipt[-batch]`: a receipt that is a
  console's own item list (Switch on-disk DLC, `entitlement_type` `dlc` or `innersloth-receipt`)
  is accepted as sent, because the console checked ownership itself; a receipt that only the
  real store can verify (Apple/Google, Microsoft Store XSTS, Epic Games Store) is refused with 403.
  A new console platform whose receipts are console-checked lists needs no change there.
- Game version: the Switch 2026.18.0 build reports `2026.7.15` revision 0 (build 7239), which
  Impostor `openpak-v1.10.8` already lists in its 18.0 compatibility group with PC and mobile,
  so Switch rooms and PC/mobile rooms of the same release are one pool.
- The matchmaker can name the account behind a request: the `Puid` in `/api/user` is eosd's. A
  lookup from PUID to account (for country refinement and test nodes, below) belongs in eosd,
  next to the derivation, not in this front.

## Region nodes (federation)

Every region hostname (`matchmaker[-eu|-as].among.us`, `na|eu|as.mm.among.us`) reaches this one
home front, so room codes stay global. With `OPENPAK_ROUTING_URL` (account core, e.g.
`http://openpak-account:8000`) and `OPENPAK_ROUTING_KEY` set, the front reads the routing table
(`internal/routing`, copied from the account core) and changes two replies; everything else
still proxies to home's Impostor:

- `PUT /api/games` (host): the hostname is the host's region choice (`na`/`eu`/`as`), resolved
  with service `impostor`; a node's reply names that node's Impostor (`impostor` role, IPv4
  `ip:port`). Home, an unknown hostname or an unusable address proxies as before. The front
  cannot name a Switch account (Impostor's token carries the game's product user id), so it
  resolves by token alone: no country refinement, no test nodes.
- `GET /api/games/{code}` and the legacy `POST /api/games?gameId=` (join): a code a node reported
  answers with that node's current address, whatever hostname the joiner used.

The code does not exist when the host asks where to host (the node's Impostor makes it over
UDP), so a node reports its rooms to `POST /internal/v1/amongus/rooms` with header `X-Room-Key:
$AMONG_US_ROOM_REPORT_KEY` and body `{"node":"<id>","code":<int>,"game":{<its own
/api/games/{code} Game>},"closed":false}`. Reports live in memory for 6 h (re-report to keep a
room). The endpoint exists only when `AMONG_US_ROOM_REPORT_KEY` is set.

## Matchmaker HTTP API (Switch 2026.18.0 / build 7239)

All matchmaker requests go to the active region's HTTPS host (`matchmaker.among.us`,
`matchmaker-eu.among.us`, or `matchmaker-as.among.us`; legacy `na|eu|as.mm.among.us` also route
here). Requests other than `/api/user` carry `Authorization: Bearer <matchmakerToken>`.

| Method & Path | Purpose | Response shape | Served by |
| --- | --- | --- | --- |
| `POST /api/user` | Mint a matchmaker token from `{Puid, Username, ClientVersion, Language}` (with `Authorization: Bearer <EOS UserIdToken>`, `Accept: text/plain`) | Base64-encoded JSON `{"Content":{"Puid":string,"ClientVersion":int,"ExpiresAt":ISO8601},"Hash":string}` | Impostor `TokenController`, with `ExpiresAt` normalized by `cmd/among-us` (below) |
| `PUT /api/games` (optional `?targetServer=<hash>`) | Pick a game server to host a new room | `{"Ip":uint32,"Port":uint16}` (IPv4 with first octet in low byte) | `cmd/among-us` (region node) or Impostor `GamesController` (home) |
| `GET /api/games/{gameId}` | Look up an existing room by numeric code (client probes all regions starting with current) | `{"Errors":MatchmakerError[]?,"Game":GameListing?}` | `cmd/among-us` (reported node room) or Impostor `GamesController` |
| `POST /api/games?gameId={code}` | Legacy join-by-code host lookup | `{"Ip":uint32,"Port":uint16}` | `cmd/among-us` (reported node room) or Impostor `GamesController` |
| `GET /api/games/filtered?filter=<url-encoded JSON>` | Public room browser list | `{"Games":GameListing[],"Metadata":{"AllGamesCount":int,"MatchingGamesCount":int}}` | Impostor `GamesController` |
| `GET /api/filters` | Permitted matchmaking filter keys | `{"filters":["Tags","NumImposters",...]}` | Impostor `FiltersController` |
| `GET /api/filtertags?lang=<GameKeywords uint32>` | Extra lobby filter tag strings merged into client defaults | JSON string array `string[]` (e.g. `[]`) | `cmd/among-us` converts Impostor's `404` into `200 []` (passes non-404 through if Impostor implements it) |

Two Impostor gaps affect the Switch build and are compensated by `cmd/among-us` until fixed
upstream in `openpak/impostor`:

1. **Expired `POST /api/user` tokens (`ExpiresAt`):** The Switch client validates
   `Content.ExpiresAt >= DateTime.UtcNow` and `Content.ClientVersion == broadcastVersion` before
   reusing a cached matchmaker token, discarding the cache and re-running `POST /api/user`
   whenever `ExpiresAt` is in the past. Impostor's `TokenController` defaults `ExpiresAt` to
   `2012-12-21T00:00:00` (always expired) and never verifies `Hash` or `ExpiresAt` on subsequent
   requests. `cmd/among-us` inspects `200 OK` responses from `POST /api/user` and rewrites any
   past or missing `Content.ExpiresAt` to `now + 24h` UTC while preserving all other fields and
   quoting. Upstream fix needed in `impostor`: set `TokenPayload.ExpiresAt` to `DateTime.UtcNow.AddHours(24)`
   (or similar future UTC time) in `Impostor.Server/Http/TokenController.cs`.
2. **Missing `GET /api/filtertags`:** The Switch client requests `GET /api/filtertags?lang=<uint32>`,
   deserializes the body as a `HashSet<string>`, and unions it into the default filter tag set.
   Impostor has no controller for `/api/filtertags` and returns `404`. `cmd/among-us` rewrites a
   `404` on `GET /api/filtertags` to `200 OK` with `[]` so the client keeps its built-in defaults
   and records a completed refresh. Upstream fix needed in `impostor`: add a `GET /api/filtertags`
   action to `FiltersController.cs` returning `200 []` (or configured tag strings).

## Switch game connection

Harbor with Among Us 2026.18.0 (build 7239) and the matching OpenPak
Switch Patcher overlay reached a private Classic room on The Skeld on
2026-12-16. The region settings had `UseDtls=false`. The client first
sent datagrams to UDP 22605 for about five seconds. No service answered
there. Gameplay then used plain Hazel directly on Impostor UDP 22603.
The separate DTLS front listens on UDP 22606. A successful relay self-test
does not establish which transport the client used.

### Why the client probes UDP 22605 (`port + 2`) vs UDP 22606 (`port + 3`)

The Switch client's built-in default regions (`North America`, `Europe`, `Asia`) are defined
with `UseDtls=false`, whereas cloning a default region on first boot (when no `regionInfo.json`
exists yet) forces `UseDtls=true`. On subsequent boots, loading `regionInfo.json` merges the
stored list with the built-in defaults by replacing matching entries directly, resetting
`UseDtls` back to `false`:

- **First boot (`UseDtls=true`):** Online connections open DTLS directly to `port + 3`
  (UDP `22606`, handled by `dtls-front` with OpenPak's pinned DTLS certificate patch) and carry
  the matchmaker token and EOS PUID inside the Hazel connection handshake.
- **Subsequent boots (`UseDtls=false`):** Online connections first open a DTLS auth-nonce
  connection to `port + 2` (UDP `22605`, same pinned certificate) and send the broadcast version,
  platform tag (`8`), matchmaker token, and EOS PUID, expecting a Hazel tag-`1` reply carrying a
  4-byte `uint32` nonce. Because nothing currently listens on UDP `22605`, the DTLS connection
  retransmits `ClientHello` until its 5-second disconnect timeout elapses; the subsequent 5-second
  nonce wait exits immediately once the auth connection is torn down, and the client then connects
  over plain Hazel UDP directly to `port` (UDP `22603`) with nonce `0` (7.5 s disconnect timeout).
  Adding an optional DTLS nonce responder on UDP `22605` in `dtls-front` (returning a tag-`1`
  `uint32` nonce and closing) would eliminate the 5-second startup delay on `UseDtls=false` boots.

### Verified behavior and repeated-hosting black screen

Account sign-in survived a restart. Impostor accepted HostGame, JoinGame
and SetActivePodType. This JoinGame was the host entering its own room.
Movement and settings worked. Room lookup returned 200 while the room
was active and 404 after the host left. Find Game returned 200 with an
empty list. A second account joining by code, a complete match and a
qualifying Rewards session remain unverified.

Repeated hosting is intermittent. Two consecutive rooms worked in the
same process. On two other attempts after leaving a room, the matchmaker
returned HTTP 200 but the screen stayed black before a new HostGame
arrived. Restarting the game restored hosting. Check the game server's
HostGame and JoinGame records before treating HTTP success as a room.

Client state-machine analysis explains why the black screen can stick after leaving a room:

- Confirming room creation activates a full-screen black fade overlay (`0.2 s`) and yields room
  creation without ever hiding that overlay when the coroutine returns; clearing the screen relies
  entirely on loading either `OnlineGame` (when `JoinGame` succeeds) or `MainMenu` (on disconnect
  or `HostId < 0`).
- Leaving a room via `ExitGame` (`210`) tears down the UDP connection and resets `mode` and
  `GameState` to `0`, but intentionally skips clearing `GameId` and `HostId`, leaving stale
  non-zero `GameId` and non-negative `HostId` from the previous room.
- On the next host attempt, `WaitForConnectionOrFail` considers a `HostAndClient` connection
  complete as soon as the socket reports `Connected` with `GameId != 0 && HostId >= 0`, while the
  connect coroutine only zeroes `GameId` after observing `Connected` on its own frame. If
  `WaitForConnectionOrFail` observes `Connected` before `GameId` is cleared (or exits while stale
  `HostId >= 0` remains), the host coroutine sees `HostId >= 0` and exits without loading
  `MainMenu`, leaving the black fade overlay stuck on screen.
- Re-testing repeated hosting in Harbor after deploying the `POST /api/user` expiry fix and
  `GET /api/filtertags` handler (and optionally a `22605` auth-nonce responder to remove the 5 s
  probe stall) is still needed to measure whether eliminating the redundant token refresh and 5 s
  UDP stall eliminates or reduces the race in practice.
