# Technical Reference — Staging Self-Service Platform

Acuan teknis untuk siapa pun yang akan mengembangkan lebih lanjut. Untuk
panduan pemakaian end-user, lihat `../USER_GUIDE.md`. Untuk ringkasan fitur +
runbook operasional, lihat `README.md`.

---

## 1. Arsitektur & filosofi

- **Satu binary Go (stdlib-heavy) + SQLite embedded (pure-Go, no CGO) +
  server-rendered `html/template`.** Tidak ada Node build, tidak ada DB
  server terpisah, tidak ada frontend framework. Alasan: host staging sudah
  sangat sibuk (load ~9.6, RAM nyaris penuh saat platform ini dibuat) —
  stack harus seringan mungkin.
- **Read-only terhadap staging** untuk semua hal selain (a) deploy lewat Jenkins
  dan (b) stop/start env (`internal/discovery/lifecycle.go`, dipicu tombol admin
  atau otomatisasi di `internal/web/auto_power.go`). Stop/start hanya memanggil
  `docker inspect` dan `docker compose -p <project> stop|start` — tidak pernah
  `down` atau `-v`. Discovery tidak pernah menulis ke `/data/app` atau nginx config.
- **Semua state aplikasi (users, sessions, bookings, deployments, audit) ada
  di satu file SQLite** (`data/platform.db`), di-mount sebagai volume Docker
  agar persist antar restart/redeploy container.
- Container platform berjalan **terpisah** dari container aplikasi staging
  (watersheep/fisherman punya Docker network sendiri) — implikasinya dibahas
  di §4.7 (runtime version check) dan §7 (mounts).

## 2. Struktur kode

```
main.go                        entrypoint: load config, wire semua service, start HTTP server
internal/
  config/       config.go      load config.json + default values
  store/                       lapisan SQLite (satu *sql.DB, MaxOpenConns=1)
    schema.sql                 skema DDL, di-embed & dijalankan idempoten saat startup
    store.go                   Open()/Close(), migrasi kolom (ensureColumn), Backup(), helper nowUTC()
    users.go                   CRUD user, bcrypt, temp password
    sessions.go                cookie session token
    reservations.go            booking per-slot per-hari, cek overlap transaksional
    collaborators.go           co-owner booking: request/approve/reject/leave/revoke, IsHolder
    deployments.go             riwayat deploy, log baris per baris, slot lock
    environments.go            inventory env (ports, probe/log URL, log path SSH, MinIO), desired state
    discovery_runs.go          draft hasil discovery yang di-review admin
    settings.go                app_settings (mis. auto power on/off)
    slots.go                   slot_settings (hidden/show)
    audit.go                   audit_logs, search
  auth/                        login, RBAC, middleware
    auth.go                    Authenticator, LoadUser/RequireUser/RequireAdmin, session cookie
    apikey.go                  RequireAPIKey (Bearer), APIKeyLookup/ConfigKeys, WriteAPIError
    handlers.go                POST /auth/login, GET/POST /reset-password, /logout
    render.go                  render halaman login/reset-password
  discovery/                   baca status env (read-only, kecuali lifecycle.go)
    discovery.go                StatusStaging(), probeServices(), newWBOService()
    automation.go               StatusAutomation() + portServices()
    production.go               StatusProduction() (env production-like, probe per URL)
    probe.go                    curl /actuator/info & WBO details.json (up/down + versi), parseRunningCommit
    agent_versions.go           list build Agent (agent-<commit>.zip) dari MinIO per env, probeSlots()
    inventory.go                DiscoverStaging/DiscoverAutomation: `docker ps` (lokal / SSH)
    seed.go                     isi inventory awal dari `.env` slot saat DB masih kosong
    lifecycle.go                stop/start env (`docker compose -p <project> stop|start`)
    logs.go                     baca/stream/search `docker logs` on-demand (tanpa simpan ke DB/disk)
    http_logs.go, ssh_logs.go   log dari Log URL (HTTP Range) / Log Path (SSH)
    nginx.go                    parse nginx sites-enabled -> domain per slot
    model.go                    tipe Slot/Service + Slot.Overall() (health badge)
  jenkins/      jenkins.go     client Jenkins: Trigger/ResolveBuild/BuildStatus/ConsoleText
  deploy/       deploy.go      orkestrasi deploy: cek booking, slot lock, state machine, watcher goroutine
  web/                         HTTP handlers + template
    web.go                     Server struct, routing, status loop + cache, dashboard handler
    bookings.go                handler booking + co-owner (request/decide/leave/revoke), collabViewsFor
    booking_history.go         matrix & tabel riwayat booking di dashboard
    deploy_handlers.go         handler deploy + SSE log stream
    logs_handlers.go           handler /logs, /logs/stream (SSE), /logs/download, /logs/search (tanpa storage)
    admin_handlers.go          handler admin (users/slots)
    admin_production.go        /admin/production: tambah/edit env manual (probe/log URL, log path, MinIO)
    discovery_handlers.go      /admin/discovery: jalankan discovery, review draft
    env_power.go, auto_power.go stop/start env manual & otomatis
    audit_handlers.go          /audit + export CSV
    api_v1.go                  REST API /api/v1 (JSON, API key): tabel apiEndpoints(), DTO, handler
    apidocs.go                 /api/docs + /api/openapi.yaml (go:embed)
    apidocs/openapi.yaml       kontrak API (sumber kebenaran dokumentasi)
    apidocs/swagger-ui/        Swagger UI 5.34.0 hasil vendor (Apache-2.0), tanpa CDN
    templates/*.html           html/template, di-embed via go:embed
    static/style.css           satu file CSS, di-embed
```

## 3. Alur request penting

### 3.1 Auth
- `POST /auth/login` → `store.VerifyPassword` (bcrypt) → set cookie session
  (`internal/auth/auth.go:setSession`) → kalau `MustResetPassword`, redirect
  paksa ke `/reset-password`.
- `LoadUser` middleware (dibungkus di lapisan terluar `Handler()`) menaruh
  `*store.User` ke context di **setiap** request (termasuk publik) supaya
  handler downstream bisa `auth.UserFrom(ctx)`.
- `RequireUser`/`RequireAdmin` adalah middleware terpisah yang dipasang
  per-route di `web.go`.
- **Tidak ada pembuatan akun lewat login.** Akun hanya dibuat oleh admin
  (`/admin/users/create`) atau oleh `bootstrapAdmin()` di `main.go` sekali
  saat `CountUsers() == 0`.

### 3.2 Booking
- `store.CreateReservation` (`reservations.go`) melakukan cek overlap +
  insert dalam **satu transaksi SQL** — mencegah race condition dua booking
  bentrok di slot+tanggal yang sama.
- Booking menyimpan username akun untuk otorisasi dan snapshot nama, tim,
  serta purpose untuk tampilan/riwayat. Nama, tim, dan purpose wajib diisi
  pada form; booking lama di-backfill dengan username sebagai nama dan tim
  kosong.
- Booking selalu whole-day (00:00:00–23:59:59 lokal), lihat
  `bookings.go:parseBookingDate`.
- `ExpireDue()` dipanggil lazy di awal `ListActive()`/`ActiveForSlot()` untuk
  menandai booking yang lewat tanggal sebagai `expired` — tidak ada cron
  terpisah untuk ini.

### 3.2a Co-owner booking
Satu booking boleh punya **satu owner dan, setelah di-approve owner, satu
co-owner** — dipakai saat QA dan engineer berpasangan mengerjakan tugas yang
sama dan keduanya butuh akses deploy ke env yang sama.

- Model data: tabel `reservation_collaborators` (`store/schema.sql`), bukan
  kolom kedua di `reservations`. Setiap request menjadi baris baru berstatus
  `pending` → `approved`/`rejected`/`revoked`; histori tidak pernah ditimpa,
  dipakai untuk audit (`store/collaborators.go`).
- **Hanya satu baris `pending`/`approved` aktif per reservation** pada satu
  waktu (dicek dalam transaksi di `RequestCollaborator`, sama seperti cek
  overlap booking) — begitu statusnya berubah jadi `rejected`/`revoked`, slot
  co-owner terbuka lagi untuk orang lain.
- Owner **tidak bisa** request co-ownership atas booking miliknya sendiri
  (`ErrCollabIsOwner`); request hanya boleh berasal dari non-owner — siapa
  yang membuat booking lebih dulu (QA atau engineer) tidak relevan terhadap
  desain, keduanya cuma "owner"/"non-owner".
- **`store.IsHolder(res, userID)` adalah satu-satunya tempat yang dipakai
  untuk mengecek "siapa yang boleh bertindak atas env ini"** (dipakai
  `deploy.checkBooking`): true untuk owner atau co-owner `approved`, **dan
  selalu false kalau `res.Status != active`** — begitu booking berakhir
  (release/expired/override), owner maupun co-owner otomatis kehilangan akses
  tanpa perlu menyentuh baris `reservation_collaborators` sama sekali. Ini
  penting: jangan cek `res.UserID == userID` secara langsung di kode baru,
  selalu lewat `IsHolder`.
- **Leave vs revoke** keduanya berakhir di status `revoked` yang sama — satu
  dipicu oleh co-owner sendiri (`handleCollabLeave`), satu oleh owner/admin
  (`handleCollabRevoke`). Dibedakan hanya di audit log (`LEAVE_COLLAB` vs
  `REVOKE_COLLAB`), bukan di kolom `status`. Ini sengaja — lihat komentar di
  `store.RevokeCollaborator` sebelum menambah status baru.
- **Listing halaman bookings** (`collabViewsFor` di `bookings.go`) memanggil
  `store.CollaboratorsForReservations` (jamak, **satu query batch** untuk
  semua booking aktif di halaman — mengembalikan hanya baris
  `pending`/`approved`). Jangan ganti dengan loop yang memanggil
  `CollaboratorsForReservation` (tunggal) per baris; itu N+1 query dan pernah
  jadi temuan review.
- Otorisasi approve/reject/revoke dicek di **handler**, bukan di store:
  `handleCollabDecide`/`handleCollabRevoke` mengizinkan owner booking atau
  admin; `handleCollabLeave` hanya mengizinkan co-owner itu sendiri (403
  untuk siapa pun lain, termasuk owner).
- UI (`templates/bookings.html`) merender state berbeda tergantung siapa yang
  login: non-owner tanpa request aktif melihat form "Request to join"; owner
  dengan request pending melihat Approve/Reject beserta nama requester;
  requester sendiri hanya melihat "Waiting for approval"; pihak ketiga hanya
  melihat "Request pending" generik **tanpa nama** (privasi — siapa yang
  request hanya terlihat oleh owner); co-owner approved melihat Leave,
  owner/admin melihat Revoke. Halaman juga menampilkan catatan cara pakai
  statis di samping kalender booking (`.collab-howto` di `style.css`).

### 3.3 Deploy
- `deploy.Service.Start()` (`internal/deploy/deploy.go`):
  1. Validasi service dikenal, branch **XOR** tag (`ErrTagNotAllow`,
     `ErrBadRef`).
  2. `checkBooking()` — admin & `!RequireBooking` bisa bypass syarat booking,
     TAPI tetap ditolak kalau slot sedang dibooking **orang lain**
     (`ErrBookedOther`). User biasa wajib punya booking aktif untuk slot itu
     sendiri (`ErrNotBooked`).
  3. `store.CreateDeployment` — mengunci slot (tabel `slot_locks`); kalau
     slot masih ada deployment aktif, ditolak (`ErrSlotBusy`, lihat
     `store/deployments.go`).
  4. `jenkins.Trigger()` → dapat queue URL dari header `Location`.
  5. Goroutine `watch()` di background: poll queue → resolve build number →
     poll status sambil menyimpan baris log baru ke `deployment_logs` →
     tandai `success`/`failed`/`error` saat build selesai (deadline 60 menit).
- `handleDeployStream` (SSE) di `deploy_handlers.go` membaca
  `deployment_logs` tiap 1.5 detik dan mem-flush baris baru ke client;
  berhenti otomatis begitu status deployment tidak lagi aktif.
- **Rollback**: `deploy.Service.Rollback()` mencari
  `PreviousSuccess(slot, service, excludeID)` lalu memanggil `Start()` lagi
  dengan ref yang sama. Endpoint `/deploy/rollback` dijaga admin-only di
  level route (`RequireUser`) + cek eksplisit `u.IsAdmin()` di handler.

### 3.4 Discovery (dashboard)
Lihat §4 untuk detail lengkap alur scan + caching.

### 3.5 Service Logs (`/logs`)
- Menampilkan log container (`watersheep` dan `fisherman`, tidak termasuk static `wbo`) untuk setiap env aktif (staging maupun automation) yang tidak di-hide.
- **Zero storage**: log **tidak pernah** disimpan ke SQLite, file, maupun cache memori server. Setiap permintaan langsung memanggil `docker logs` on-demand (`internal/discovery/logs.go`: lokal lewat `/var/run/docker.sock` untuk staging, lewat SSH `docker logs` untuk automation).
- **Batasan resource** agar tetap aman pada `mem_limit: 192m` / `cpus: 1.0`:
  - Fetch/download dibatasi 1x baca maksimal `2 MiB` (`maxLogBytes`) dengan timeout 30 detik dan semaphore konkuren (`logFetchSem` = 8).
  - Live stream (`/logs/stream`, SSE) dibatasi tail awal maksimal `500` baris (`MaxLogStreamTail`), buffer per baris `64 KiB` (`maxLogLineBytes`), durasi maksimal 10 menit (`logStreamMaxDuration`), dan maksimal 6 stream bersamaan (`logStreamSem` = 6; di atas batas mengembalikan HTTP 429). Di browser, buffer tampilan dibatasi 2000 baris terakhir.

## 4. Discovery & caching — bagian paling sering berubah

Ini bagian yang paling banyak diperbaiki selama pengembangan, jadi paling
penting dipahami sebelum menyentuhnya lagi.

### 4.1 Dua pekerjaan terpisah: discovery vs status
- **Discovery** (env apa saja yang ada + port-nya): `docker ps` lokal untuk
  staging dan lewat SSH untuk automation (`inventory.go`). **Hanya jalan saat
  admin menekan "Run discovery"** di `/admin/discovery`; hasilnya draft yang
  di-review lalu Save/Discard, disimpan di tabel `environments`. Env yang
  hilang ditandai `missing` (tidak dihapus). Server yang gagal di-scan tidak
  pernah membuat env-nya ditandai missing.
- **Status** (up/down + versi): `Server.StartStatusLoop` (`web.go`) jalan
  sinkron sekali saat startup (supaya load pertama tidak kosong), lalu tiap
  `discovery.statusSeconds` (default 120). Ia **tidak** menjalankan
  `docker ps` sama sekali — hanya HTTP: `/actuator/info` per service, WBO
  `details.json`, dan MinIO untuk Agent versions.
- Env manual (`/admin/production`) tidak lewat discovery sama sekali; datanya
  langsung dari form admin.

### 4.2 Cache status & request path
- `refreshStatus` memeriksa staging, automation, dan production **bersamaan**
  (tiga goroutine), lalu menukar cache (`stagingStatus`/`automationStatus`/
  `productionStatus`, dilindungi `statusMu`) sekaligus. Satu siklus memakan
  waktu kategori paling lambat, bukan jumlah ketiganya.
- Di dalam tiap kategori, semua probe service jalan paralel
  (`probeServices`, goroutine per service) dan berjalan **bersamaan** dengan
  lookup MinIO (`probeSlots`). Timeout probe 6 detik (`probeTimeout`), retry
  sekali kalau timeout (link ZeroTier yang baru bangun / GC pause JVM).
- Semua handler HTTP **hanya membaca cache** (`cachedStatus`,
  `cachedProductionStatus`) — tidak pernah memicu probe sendiri, jadi klik
  user tidak pernah menunggu jaringan. Pengecualian yang disengaja: setelah
  admin menyimpan env di `/admin/production` atau menyimpan hasil discovery,
  `refreshStatus` dipicu di background (`context.Background()`, **bukan**
  `r.Context()` yang langsung batal begitu handler selesai).
- Env yang di-stop dengan sengaja (`Desired == stopped`) ditampilkan abu-abu
  (`markStopped`), bukan merah; MinIO-nya tidak ditanyai.

### 4.3 Timeout `docker ps` (discovery)
`discoverTimeout` di `inventory.go` = 90 detik. Host staging punya ~50
container dan sering sibuk; `docker ps` di sana bisa memakan puluhan detik.
Aman karena discovery jalan di background (`runDiscovery`) dan hanya dipicu
admin, tidak menahan halaman.

### 4.4 `docker.sock` harus read-write, bukan `:ro`
Di `docker-compose.yml`, mount `/var/run/docker.sock` **jangan** diberi
suffix `:ro`. Koneksi ke Unix domain socket butuh akses tulis pada file
socket itu sendiri walau perintahnya read-only (`docker ps`). `:ro` bikin
`docker` CLI di dalam container gagal connect sama sekali dengan
`permission denied` untuk SEMUA command.

### 4.5 Versi & commit: per service, bukan per slot
Dulu dashboard menampilkan Branch/Commit/Version per slot dari git checkout
`<slot>/<repoSubdir>` (`gitinfo.go`). Itu **dihapus** karena menyesatkan:
repo yang dibaca hanya `parkee-agent-backoffice` (WBO), sementara
watersheep/fisherman adalah jar terpisah yang di-build Jenkins lalu di-`scp`
ke slot — checkout di disk tidak ada hubungannya dengan jar yang jalan.
- Sumber kebenaran sekarang `build.version` dari `/actuator/info` tiap
  service (mis. `v3.17.0-252c29e434`). Suffix hash di-parse jadi
  `Service.RunningCommit` (`parseRunningCommit`, regex `-([0-9a-f]{7,40})$`)
  dan ditampilkan terpisah dari versi (`Service.DisplayVersion()`).
- Hash ini cocok dengan `git rev-parse` di console Jenkins, nama jar
  (`mini-agent-v3.17.0-252c29e434-slim.jar`), dan notifikasi Telegram
  (dihasilkan `gradle-git-version` + `bootBuildInfo`).
- Config `discovery.repoSubdir` sudah tidak dipakai (field JSON yang tidak
  dikenal diabaikan, jadi config lama tetap jalan).

### 4.5b Agent versions dari MinIO
`internal/discovery/agent_versions.go`: Agent jalan di mesin client, tidak
ada endpoint untuk di-probe. `deploy.sh` meng-upload tiap build sebagai
`agent-<commit 40 hex>.zip` ke `agent-parkee-app/agent/` di MinIO milik
masing-masing env (build lama tidak dihapus). Kredensial MinIO disimpan per
env (`environments.minio_config`, diisi di `/admin/production`; endpoint
`http://...` dari `server.properties` dinormalisasi jadi `host:port`).
Dashboard menampilkan semua build (terbaru dulu). Lookup jalan bersamaan
dengan probe service (`probeSlots`), dilewati untuk env yang di-stop, dan
kalau gagal kartu menampilkan "Agent versions: MinIO error (...)". Endpoint
`.local` dengan SSL memakai TLS tanpa verifikasi (sama seperti probe WBO).

### 4.6 WBO bukan container Docker
WBO (Web Backoffice) adalah frontend statis yang disajikan nginx — **bukan**
container seperti watersheep/fisherman. Direpresentasikan sebagai `Service`
semu (`newWBOService()` di `discovery.go`) dan dicek lewat **HTTP**, tidak
dari disk:
- URL: `https://<domain>/details.json`. Domain diambil dari nginx config yang
  `root`-nya menunjuk ke `dist/` slot itu (`wboDomainsBySlot`, domain publik
  diutamakan, lalu `.local`), atau dari template `discovery.wboUrl` /
  `automation.wboUrl`, atau override manual (`probeurl_wbo` di
  `/admin/production`). Hanya **satu** URL yang dicoba (domain yang tidak
  menjawab memakan satu timeout penuh).
- 2xx = up; field `version` di JSON (mis. `v1.22.0-e5c0badf`) jadi
  `RunningVersion`. Halaman SPA fallback (2xx tanpa JSON) tetap dihitung up.
- Nama `.local` memakai sertifikat self-signed → `insecureProbeClient`
  (setara `curl -k`); domain publik tetap diverifikasi.
- Tanpa URL sama sekali → `unknown` (abu-abu), tidak membuat slot merah.
- WBO tetap dicek saat env di-stop (nginx tetap menyajikannya).

### 4.7 Versi runtime watersheep/fisherman via Actuator
`internal/discovery/probe.go` (`probeActuator` / `probeActuatorURL`):
- GET `http://<probeHost>:<port>/actuator/info` (staging:
  `discovery.probeHost`, default `host.docker.internal`; automation:
  `automation.host`), atau URL penuh untuk env manual / production
  (`probeURLs`). 2xx = up, `build.version` = `RunningVersion`, lalu suffix
  hash-nya di-parse jadi `RunningCommit` (lihat §4.5).
- **`host.docker.internal` butuh `extra_hosts: host-gateway`** di
  `docker-compose.yml` — tidak otomatis di Docker Linux. Nama `*.pos-parkee.local`
  juga harus diulang di `extra_hosts` karena container punya `/etc/hosts`
  sendiri.
- Concurrency & timeout: lihat §4.2.
- `Service.RunningVersion` dipakai bersama oleh watersheep/fisherman (dari
  actuator) dan WBO (dari `details.json`) supaya template dashboard tidak
  perlu tahu bedanya.

### 4.8 Waktu: disimpan UTC, ditampilkan lokal
Semua timestamp di DB disimpan sebagai teks RFC3339 UTC (`nowUTC()`), yang
urut secara leksikografis = kronologis. Untuk tampilan, struct store punya
helper `*Time()` (`AuditEntry.CreatedTime`, `Environment.LastSeenTime`,
`DiscoveryRun.StartedTime`, `User.LastLoginTime`, dll.) dan template memakai
`fmtTime` / `fmtTimeSec` yang mengonversi ke `time.Local`. `time.Local`
mengikuti `TZ` container (`TZ=Asia/Jakarta` di `docker-compose.yml`), jadi
tampil WIB; header kolom memakai `{{tzName}}`. **Jangan** render string
`CreatedAt`/`StartedAt` mentah di template baru. Export CSV audit tetap
menyimpan `time_utc` (kolom ke-2, tidak berubah) dan menambah `time_local`
di kolom terakhir.

### 4.9 Backup database
`store.Backup(dir)` menjalankan `VACUUM INTO` ke `<dir>/platform-backup.db.tmp`
lalu `rename` ke `platform-backup.db` — snapshot konsisten walau app sedang
jalan (menyalin file `.db` mentah bisa menangkap WAL setengah jadi), dan
backup lama tidak pernah hilang kalau backup baru gagal di tengah jalan.
Hanya **satu** file disimpan (ditimpa tiap kali). File dibuat `0600` karena
berisi hash password dan kredensial MinIO. Dijadwalkan oleh
`startBackupLoop` di `main.go`: 1 menit setelah start lalu tiap
`backup.intervalHours` (default 24). `backup.dir` kosong = nonaktif. Gagal
backup hanya dicatat di log (`backup: FAILED`), app tetap jalan.

## 5. Ketahanan (resilience) di beban banyak user

- **`recoverPanic` middleware** (`web.go`, lapisan terluar `Handler()`):
  panic di satu request cuma jadi 500 untuk request itu, tidak menjatuhkan
  seluruh proses Go (yang akan mematikan server untuk SEMUA user).
- **HTTP server timeouts** (`main.go`): `ReadHeaderTimeout`, `ReadTimeout`,
  `IdleTimeout` diset untuk mencegah koneksi lambat/slowloris menumpuk. **Tidak
  ada `WriteTimeout` global** karena akan memutus SSE deploy-log stream yang
  memang sengaja long-lived.
- **SQLite**: `db.SetMaxOpenConns(1)` + `busy_timeout(5000)` + WAL. Semua
  query (termasuk read) diserialisasi lewat 1 koneksi — pilihan aman untuk
  menghindari "database is locked", dan untuk beban puluhan user query-nya
  cukup ringan (milidetik) sehingga tidak jadi bottleneck nyata. **Jangan**
  naikkan `MaxOpenConns` tanpa alasan kuat — SQLite writer tetap satu.
- **Booking overlap check**: transaksi SQL tunggal (§3.2) mencegah race
  condition, bukan lock aplikasi.
- Status check sepenuhnya lepas dari request path (§4.2) — beban N user
  klik dashboard bersamaan = N kali baca cache in-memory, bukan N kali probe.
- **CPU cgroup quota vs GOMAXPROCS** (`docker-compose.yml`): container
  dibatasi `cpus`, tapi Go runtime di dalamnya tidak otomatis tahu soal
  quota itu — `GOMAXPROCS` default mengikuti jumlah core **host** (mis. 12),
  bukan jatah cgroup. Begitu lebih dari satu goroutine perlu jalan
  bersamaan (scan tick background, watcher goroutine deploy yang polling
  Jenkins, SSE log stream, request HTTP baru), kernel CFS quota
  men-throttle seluruh proses sampai periode berikutnya. Gejalanya:
  navigasi antar halaman sesekali "ngehang" beberapa ratus ms–beberapa
  detik secara **acak**, tidak bisa direplikasi dengan sengaja (karena
  tergantung timing goroutine background lain), dan terasa seperti
  "menunggu scan" padahal scan sudah lepas dari request path. Bukan bug
  logic — ini murni resource-limit. Mitigasi: set `GOMAXPROCS=1` (biar Go
  scheduler tidak coba pakai lebih dari 1 core sekaligus) + longgarkan
  `cpus` kalau host punya ruang. Kalau isu serupa muncul lagi meski sudah
  di-set, coba naikkan `cpus` lebih lanjut sebelum curiga ke kode.

## 6. Konfigurasi (`config.json`)

Lihat `config.example.json` untuk template lengkap. Poin yang sering
terlewat:

| Key | Catatan |
|---|---|
| `discovery.statusSeconds` | interval status check background (§4.2), default 120. Juga dipakai sebagai interval `<meta refresh>` dashboard |
| `discovery.refreshSeconds` | sisa config lama, **tidak dipakai** lagi oleh kode (auto-refresh dashboard mengikuti `statusSeconds`) |
| `discovery.probeHost` | host untuk curl port staging; `host.docker.internal` di dalam container |
| `backup.dir` / `backup.intervalHours` | backup DB otomatis (§4.9). `dir` kosong = nonaktif; path di **dalam** container (mount direktori host ke sana) |
| `deploy.requireBooking` | kalau `true`, user non-admin wajib punya booking aktif di slot yang sama untuk bisa deploy |
| `deploy.jenkinsToken` | SECRET, shared untuk semua job Jenkins (bukan per-service) |
| `auth.secure` | wajib `true` kalau sudah di belakang HTTPS (cookie `Secure` flag) |
| `api.keys` | API key statis untuk `/api/v1`. Yang disimpan hanya hash `sha256:<hex>` (bukan key asli), plus `name` unik dan `scopes` (wajib minimal satu). Divalidasi saat startup (`Config.validateAPI`): entri salah = server menolak start |
| `hiddenSlots` | daftar slot yang disembunyikan lewat config (terpisah dari `slot_settings` di DB yang diatur admin via UI `/admin/slots`) — keduanya di-OR-kan (`Config.Hidden()` + `store.HiddenSlots()`) |

## 7. Docker & mounts (`docker-compose.yml`)

| Mount | Mode | Kenapa |
|---|---|---|
| `./config.json` | `:ro` | config aplikasi |
| `./data` | rw | SQLite DB, haru (`.env` untuk seed awal, `root` nginx untuk mapping WBO) |
| `/etc/nginx/sites-enabled` + `sites-available` | `:ro` | mapping domain per slot (sites-available perlu karena entri sites-enabled biasanya symlink) |
| `/home/parkee/.ssh/id_rsa` → `/app/secrets/automation_key` | `:ro` | SSH ke server automation (discovery, log, env power) |
| `<HOST_BACKUP_DIR>` → `/app/backup` | rw | backup DB (§4.9), opsional — isi lalu un-comment di compose |
| `extra_hosts: host.docker.internal:host-gateway` + nama `*.pos-parkee.local` | — | wajib di Linux untuk probe actuator; nama `.local` untuk probe WBO |
| `cpus: 1.0`, `mem_limit: 192m`, `GOMAXPROCS=1` | — | sengaja kecil, host staging sudah sibuk (lihat §5 soal CFS quota)
| `extra_hosts: host.docker.internal:host-gateway` | — | wajib di Linux, dipakai `runtime_version.go` untuk menjangkau container lain |
| `cpus: 0.5`, `mem_limit: 192m` | — | sengaja kecil, host staging sudah sibuk. Kalau nanti scan/HTTP checks makin berat, ini kandidat pertama untuk dinaikkan |

## 8. Testing

- `internal/auth`, `internal/config`, `internal/store`, `internal/deploy`,
  `internal/web` punya test suite (`go test ./...`). Tes `internal/web`
  sebaiknya dijalankan dengan `TZ=Asia/Jakarta` (sama dengan produksi) dan
  sesekali `TZ=UTC`. Co-owner booking punya juga punya test: `docker`/`ssh`
  diganti script palsu (`fakeLogsBin`, `fakeSSHBin`), HTTP & MinIO lewat
  `httptest.Server` (termasuk XML S3 `ListObjectsV2` palsu untuk MinIO).
- Test helper `internal/web/admin_users_test.go:newTestServer` membuat
  `Server` lengkap dengan DB sementara dan memanggil
  `srv.refreshStatus(context.Background())` sekali; test yang mengubah env
  lalu membaca dashboard harus menunggu refresh async (polling dengan
  deadline, lihat `TestDashboard_ShowsAgentVersionsDropdown`).
- Fitur yang menambah goroutine sebaiknya dites dengan `go test -race`.
- Go modul memakai `go 1.21` (sama dengan `golang:1.21-alpine` di
  Dockerfile). Dependency di-pin supaya tetap kompatibel dengan 1.21 —
  mis. `minio-go/v7` di v7.0.70, karena versi terbaru butuh Go ≥1.26. Dengan
  Go lokal yang lebih baru, cek kompatibilitas dengan
  `GOTOOLCHAIN=go1.21.13 go build ./...`).
- Build/test butuh toolchain Go lokal di `/tmp/go` (bukan dari package
  manager OS) — lihat `README.md` bagian "Build/test commands" untuk versi
  persis & alasan pin versi (`modernc.org/sqlite`, `x/crypto` pinned supaya
  cocok dengan Go 1.21).

## 8a. REST API `/api/v1` (API key + docs)

Sengaja terpisah dari UI HTML: UI memakai cookie sesi dan form (respons
redirect 303), sedangkan `/api/v1` hanya menerima `Authorization: Bearer <key>`,
selalu menjawab JSON, dan **menolak cookie** (tidak ada risiko CSRF dari
browser).

- **Auth**: `auth.RequireAPIKey(lookup, scope, next)`. Key dicocokkan lewat hash
  SHA-256 dengan `subtle.ConstantTimeCompare` terhadap semua key (tanpa early
  exit). 401 = key tidak ada/salah, 403 = key sah tapi tanpa scope. Middleware
  hanya bergantung pada interface `auth.APIKeyLookup`; sumber key saat ini
  `ConfigKeys` (dari `config.json`). Kalau nanti butuh key di database/UI, cukup
  tulis implementasi `APIKeyLookup` baru dan ganti di `web.NewServer` — handler
  dan docs tidak berubah.
- **Error seragam**: `auth.WriteAPIError` -> `{"error":{"code","message"}}`. Path
  `/api/v1/*` yang tidak dikenal juga JSON 404 (bukan redirect `/login` milik `/`).
- **DTO terpisah** (`apiBooking`) dari `store.Reservation`, agar field internal
  (mis. `UserID`) tidak bocor dan kontrak tidak ikut berubah saat struct
  penyimpanan berubah.
- **Waktu**: input `YYYY-MM-DD` ditafsirkan di `bookingLoc` (WIB); `to` berupa
  tanggal berarti sampai akhir hari itu. Rentang memakai logika overlap
  `start < to AND end > from` (sama dengan dashboard, via `store.ListHistory`).
  Output selalu RFC3339 dengan offset. Ingat sejarah bug UTC vs WIB di
  `store.fixLegacyUTCBookings` — jangan format waktu API tanpa `.In(bookingLoc)`.
- **Paginasi** offset dengan urutan stabil (`start`, lalu `id`).
- **Versi**: menambah field/endpoint tetap di `/api/v1` (klien wajib mengabaikan
  field tak dikenal); perubahan yang merusak kompatibilitas = `/api/v2`.

### Menambah endpoint API baru

1. Tulis handler `handleAPIXxx` di `api_v1.go` (DTO + validasi; error lewat
   `auth.WriteAPIError`).
2. Tambahkan konstanta scope baru dan satu baris di `apiEndpoints()`.
3. Tambahkan operasi yang sama di `apidocs/openapi.yaml`, termasuk
   `x-required-scope: <scope>`.
4. `go test ./internal/web/` — `TestOpenAPISpecMatchesRoutes` gagal kalau kode
   dan spec tidak sama (rute, method, scope), dan
   `TestAPIBookingsResponseMatchesSchema` memvalidasi respons nyata terhadap
   skema. Lengkapi dengan tes seperti `api_v1_test.go`.
5. Beri scope itu ke key yang berhak di `config.json`.

### Docs

`/api/docs` dan `/api/openapi.yaml` publik (tanpa data/secret). Swagger UI
(`swagger-ui-dist` 5.34.0) di-vendor ke `apidocs/swagger-ui/` dan di-embed, jadi
tidak perlu internet; halaman memakai CSP `script-src 'self'`. Untuk upgrade:
unduh tarball npm versi baru, cocokkan shasum, ganti 3 file
(`swagger-ui-bundle.js`, `swagger-ui.css`, `favicon-32x32.png`) + `LICENSE`.
Tes `TestAPIDocsServed` memastikan halaman tidak memanggil URL eksternal.

## 9. Kalau mau menambah fiturtidak boleh panic atau bikin seluruh status
   check gagal karena satu sumber data error. Kalau kegagalan perlu terlihat
   user, simpan alasannya di field sendiri (pola `Slot.AgentVersionsError`).
2. Kalau panggilan bisa mahal & dilakukan per-item (per-slot/per-service),
   jalankan concurrent (lihat `probeServices` / `attachAgentVersions` —
   goroutine + `sync.WaitGroup`, tiap goroutine hanya menulis field miliknya
   sendiri) supaya total waktu tidak naik linear. Lewati env yang di-stop
   kalau sumbernya ikut matikosong, jangan
   panic atau bikin seluruh `Scan()` gagal karena satu sumber data error).
2. Kalau panggilan bisa mahal & dilakukan per-item (per-slot/per-service),
   pertimbangkan concurrency (lihat pola `fetchRunningVersions` — goroutine +
   `sync.WaitGroup`) supaya total waktu scan tidak naik linear.
3. Jangan pernah menjadikan satu sumber data gagal sebagai alasan membuang
   data lain yang sudah berhasil didapat (lihat §4.2) — partial data lebih
   baik daripada halaman kosong.
4. Field baru di `Service`/`Slot` (`model.go`) harus dirender di
   `templates/dashboard.html` dengan fallback yang jelas (`{{if .Field}}`)
   supaya slot lama/service yang belum punya data itu tidak rusak
   tampilannya.
