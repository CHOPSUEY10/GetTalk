# GetTalk Security — Sistem Telemetri & Deteksi Intrusi (IDS / SIEM)

Modul telemetri infrastruktur berbasis *host* dan sistem deteksi intrusi (*Intrusion Detection System* / SIEM) yang independen serta bersifat pasif di dalam repositori GetTalk (`GetTalk/security/`).

## Lapisan Infrastruktur yang Dipantau

1. **Lapisan Jaringan — Firewalld (`internal/collector/firewall`):**
   - Mengalirkan (*stream*) dan mengurai event kernel/journald `FINAL_REJECT`, `REJECT`, dan `DROP`.
   - Mengekstrak IP sumber/tujuan, port, protokol, antarmuka jaringan (*interface*), serta frekuensi per IP.
   - Mengevaluasi aturan `NET-001` (*Repeated firewall rejection*) dan `NET-002` (*Port scanning indicators*).
2. **Lapisan Web — Nginx (`internal/collector/nginx`):**
   - Membaca `/var/log/nginx/access.log` (format JSON terstruktur atau format *combined*) dan `/var/log/nginx/error.log` secara inkremental dengan *checkpoint* yang aman terhadap rotasi log (`ingestion_checkpoints`).
   - Menyaring (*filter*) secara otomatis telemetri milik GetTalk SIEM sendiri (endpoint `/api/v1/*`, host `monitor.*` / `siem.*`, serta error *upstream* backend SIEM) agar aktivitas konsol maupun API SIEM tidak pernah mengontaminasi `telemetry_events` atau `system_metrics`.
   - Melacak distribusi kode status HTTP, latensi rata-rata/P95/P99, endpoint teratas, serta melakukan sanitasi URI.
   - Mengevaluasi aturan `WEB-001` (*HTTP request flood*), `WEB-002` (*Authentication failure burst*), dan `WEB-003` (*Suspicious request patterns*).
3. **Lapisan Aplikasi — PM2 (`internal/collector/pm2`):**
   - Melakukan *polling* `pm2 jlist` setiap 5 detik melalui subproses dengan batas waktu (*timeout*) tanpa pemanggilan *shell*.
   - Melacak persentase CPU, penggunaan memori, selisih *restart*, dan status proses.
   - Mengevaluasi aturan `APP-001` (*High CPU usage*), `APP-002` (*High memory usage*), dan `APP-003` (*Repeated process restart*).
4. **Korelasi Lintas Lapisan (`COR-001`):**
   - Mengorelasikan alamat IP sumber yang terverifikasi serta anomali bersamaan di lapisan Firewalld, Nginx, dan PM2.
5. **Notifikasi Email Event SIEM Tingkat *High* & *Critical* (`internal/service/notification.go`, `internal/collector/collector.go`, & `internal/detection/engine.go`):**
   - Memeriksa event keamanan SIEM yang masuk (`POST /api/v1/events` dan `POST /api/v1/siem/events`), event collector *host*, serta peringatan IDS otomatis (mis. `NET-002`, `WEB-001`, `WEB-003`, `APP-002`, `APP-003`, `COR-001`) dengan tingkat keparahan `high` dan `critical` (*case-insensitive*).
   - Mengirimkan peringatan email ke `secadmin` secara asinkron melalui *goroutine* sehingga latensi penerimaan HTTP tidak terpengaruh.
   - Menerapkan *cooldown* notifikasi per `source_ip` / per `event_id` menggunakan **Upstash Redis** (`SetNX` dengan TTL yang dapat dikonfigurasi) untuk mencegah banjir email (*email flooding*), dilengkapi validasi ketat terhadap *CRLF / header injection*.
6. **Kill Switch Server Chat GetTalk (Kontrol melalui `security/backend`):**
   - Dikendalikan oleh `secadmin` (peran `admin`) melalui endpoint terautentikasi ketat yang dilindungi CSRF pada `security/backend` (`GET/POST/PATCH /api/v1/admin/kill-switch`), dengan menyimpan status aktif/nonaktif bertipe boolean di **Redis** (kunci bawaan: `siem:backend:enabled`).
   - **Penegakan pada Server Chat GetTalk (`backend/`):** Middleware Express (`backend/src/middleware/kill-switch.middleware.js`) dan middleware Socket.IO (`backend/src/socket/middleware.js` + `handlers.js`) memeriksa kunci `siem:backend:enabled` di Upstash Redis. Ketika bernilai `false`, **Server Chat** menolak permintaan `/api/*` dengan status `503 Service Unavailable` (`SERVICE_UNAVAILABLE`) serta memblokir koneksi/event WebSocket chat, sementara **Konsol SIEM (`security/`) tetap beroperasi 100%** agar SecAdmin tetap dapat memantau dan mengaktifkan kembali Server Chat kapan saja.
   - Mencatat setiap perubahan status sakelar ke dalam log audit SIEM (`system.kill_switch_disabled` / `system.kill_switch_enabled`) dan mengirimkan email peringatan secara asinkron ke `secadmin` setiap kali Server Chat dinonaktifkan.

## Struktur Direktori

```text
security/
├── backend/          # REST API Go + Chi + pgx/v5, Broker SSE, Collector, dan Mesin IDS
├── frontend/         # Dashboard Keamanan Svelte 5 + TypeScript + Vite + Tailwind CSS v4
├── database/         # Migrasi PostgreSQL, data awal (seed), dan skema referensi
├── configs/          # telemetry.yaml, detection-rules.yaml, konfigurasi nginx & firewalld
├── scripts/          # Skrip migrasi database dan verifikasi izin akses (least-privilege)
├── deployments/      # Unit layanan systemd dan templat reverse proxy Nginx
└── docs/             # Spesifikasi OpenAPI 3.0, Panduan Deployment, dan Model Keamanan
```

## Panduan Cepat (Pengembangan)

### 1. Backend

```bash
cd security/backend
go test -v ./...
go run ./cmd/telemetry --mode=all --config=../configs/telemetry.yaml
```

Pada mode pengembangan (ketika `TELEMETRY_DATABASE_URL` tidak diatur), backend berjalan menggunakan repositori *in-memory* dan membuat akun administrator awal (*bootstrap* `secadmin`). Ketika `UPSTASH_REDIS_REST_URL` dan `UPSTASH_REDIS_REST_TOKEN` tidak diatur, backend secara otomatis menggunakan penyimpanan Redis *in-memory* dengan dukungan TTL untuk kebutuhan pengembangan dan pengujian lokal.

### Variabel Lingkungan (`security/backend/.env.example`)

| Variabel | Deskripsi | Nilai Bawaan |
|---|---|---|
| `TELEMETRY_PORT` | Port server HTTP API SIEM (dimuat dari `.env`, tidak di-*hardcode* pada `telemetry.yaml`) | *(dimuat dari `.env`)* |
| `UPSTASH_REDIS_REST_URL` | URL endpoint REST Upstash Redis | *(fallback in-memory pada dev/test)* |
| `UPSTASH_REDIS_REST_TOKEN` | Token Bearer REST Upstash Redis | *(tidak ada)* |
| `TELEMETRY_KILL_SWITCH_KEY` | Kunci Redis penyimpan status *kill switch* backend (`true`/`false`) | `siem:backend:enabled` |
| `TELEMETRY_ALERT_COOLDOWN_SECONDS` | Durasi TTL *cooldown* dalam detik (`SetNX`) untuk email peringatan kritis | *(dimuat dari `.env`)* |
| `TELEMETRY_SMTP_HOST` | Hostname server SMTP untuk peringatan kritis & peringatan *kill switch* | *(no-op pada dev/test)* |
| `TELEMETRY_SMTP_PORT` | Port server SMTP (dimuat dari `.env`, tidak di-*hardcode* pada `telemetry.yaml`) | *(dimuat dari `.env`)* |
| `TELEMETRY_SMTP_USER` | Nama pengguna autentikasi SMTP | *(tidak ada)* |
| `TELEMETRY_SMTP_PASS` | Kata sandi autentikasi SMTP | *(tidak ada)* |
| `TELEMETRY_SMTP_FROM` | Alamat pengirim untuk email peringatan SIEM | `GetTalk SIEM <no-reply@gettalk.example>` |
| `TELEMETRY_SECADMIN_EMAIL` | Alamat email penerima `secadmin` untuk peringatan kritis | `secadmin@gettalk.example` |

### 2. Frontend

```bash
cd security/frontend
npm install
npm test
npm run dev
```
