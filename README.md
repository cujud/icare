# iCare Web

Prototipe web iCare untuk pemantauan irigasi sawah. Backend dan HTML server-rendered menggunakan Go, dengan Firebase Realtime Database sebagai layanan data perangkat.

## Menjalankan

```powershell
go run .
```

Buka `http://127.0.0.1:18081`, lalu buat akun dari halaman **Daftar gratis**. Secara default, server listen di `0.0.0.0:18081` agar bisa menerima koneksi dari mesin lain seperti Cloudflare Tunnel. Alamat listen dapat diubah melalui environment variable `ICARE_ADDR`; batasi akses port tersebut dengan firewall jika tidak ingin port tersebut diakses langsung dari internet.

## Cakupan prototipe

- Registrasi dan masuk akun email/kata sandi menggunakan Firebase Authentication; profil, peran, dan petak bersumber dari Firebase Realtime Database pada `/users/{uid}`.
- Akun yang baru mendaftar berstatus `pending` dan tidak mendapat sesi sampai super admin menyetujui; penolakan menghapus akun Firebase Auth dan mencatat status/riwayat keputusan.
- Login Google, Apple, dan Facebook belum diaktifkan.
- Satu super admin mengelola petak pengguna; akun user baru tidak dapat menambah atau mengubah petak.
- Dashboard admin menampilkan statistik pendaftaran bulanan, jumlah pengguna/petak, antrean approval, dan riwayat keputusan.
- Super admin dapat memantau dan mengontrol pompa pada semua petak yang sudah ditautkan ke akun pengguna; user biasa tetap hanya dapat mengakses petaknya sendiri.
- Menu Admin, Manajemen, dan Perangkat hanya tersedia untuk super admin. User biasa mendapat Statistik, kontrol pompa pada dashboard, Riwayat, dan menu Profil.
- Admin maupun user dapat mengunggah dan menghapus foto profil PNG/JPEG maksimal 5 MB; foto disimpan di SQLite dan hanya dapat diakses oleh pemilik akun.
- Pengguna dapat mengubah nama dan nomor telepon. Reset kata sandi menggunakan kode email 6 digit melalui SMTP dan Firebase Admin.
- Riwayat memiliki pencarian teks dan filter tanggal pada maksimal 1.500 catatan terbaru; tanpa filter, pagination cursor 50 data tetap digunakan.
- Pengaturan notifikasi browser dapat menampilkan perubahan status pompa saat dashboard terbuka. Preferensi disimpan lokal di browser.
- Profil memuat tautan Edit Profil, Pengaturan, Pusat Bantuan, Syarat & Ketentuan, dan Kebijakan Privasi.
- Dashboard dan halaman Perangkat membaca status terbaru dari Firebase Realtime Database untuk petak yang memiliki ID perangkat.
- Halaman Riwayat mengambil maksimal 50 catatan per halaman di server menggunakan cursor Firebase; halaman berikut/sebelumnya tidak memuat seluruh riwayat.
- Dashboard memuat hingga 1.500 catatan riwayat perangkat untuk grafik tinggi air 24 jam, serta menampilkan lima aktivitas terakhir.
- Dashboard dan Riwayat menerima pembaruan Firebase lewat WebSocket; nilai sensor, status koneksi/node/pompa, waktu pembaruan, grafik, dan aktivitas diperbarui tanpa memuat ulang halaman.
- Navigasi Beranda, Riwayat, Perangkat, dan Profil memakai HTMX 2.0.8 yang dilayani lokal agar perpindahan halaman tidak memuat ulang seluruh dokumen; formulir autentikasi dan kontrol perangkat tetap memakai alur submit yang sudah ada.
- SQLite (`icare.db` secara default) menyimpan mirror lokal untuk sesi dan mendukung data lama; data profil/petak lama tidak otomatis dipindahkan. Lokasi file dapat diubah dengan `ICARE_DB_PATH`.
- Kontrol mode/pompa perangkat memakai node Firebase `desired`; kontrol relay hanya aktif pada mode manual dan setelah status pompa tersedia. Petak tanpa ID perangkat tidak memakai simulasi lokal.
- Tombol dinonaktifkan selama perintah dikirim dan tetap menunggu konfirmasi terbaru dari `status_pompa` sebelum bisa digunakan kembali.
- Tampilan responsif untuk desktop dan ponsel.

## Firebase Realtime Database

Backend membaca Firebase Realtime Database REST API mengikuti ekspor perangkat:

```json
{
  "devices": {
    "ESP32_Gateway": {
      "data_terkini": {
        "data_air_terbaru": true,
        "debit_air_lpm": 0,
        "flow_sudah_kalibrasi": false,
        "id_node": "NODE_01",
        "jarak_sensor_ke_air_cm": 23.2,
        "koneksi_lora": true,
        "pompa_menyala": false,
        "sensor_air_valid": true,
        "sensor_terhubung": true,
        "sinyal_lora_dbm": -49,
        "status_gangguan": "OK",
        "status_sensor_air": "OK",
        "tinggi_air_sawah_cm": 76.8,
        "total_volume_liter": 0,
        "waktu_update_server": 1795079698126
      },
      "desired": {
        "autoMode": true,
        "relayOn": true,
        "updatedAtMs": 1795089466821
      },
      "riwayat": {
        "-P6n4ZTLy3TdF0I-nnOP": {
          "id_node": "NODE_01",
          "keterangan_status": "MISSING_CONFIG",
          "mode_operasi": "MENUNGGU_KONFIGURASI",
          "pemicu_pencatatan": "BERKALA_1_MENIT",
          "pompa_menyala": false,
          "status_gangguan": "OK",
          "tinggi_air_sawah_cm": 76.8,
          "waktu_epoch_ms": 1795079683000,
          "waktu_lokal": "2026-11-19 17:14:43"
        }
      },
      "status_pompa": {
        "batas_mati_otomatis_cm": 70,
        "batas_nyala_otomatis_cm": 90,
        "keterangan_status": "MISSING_CONFIG",
        "mode_operasi": "MENUNGGU_KONFIGURASI",
        "pompa_menyala": false,
        "sensor_siap": true,
        "waktu_update_server": 1795079698126
      }
    }
  }
}
```

Path perangkat mengikuti struktur ekspor: `devices/{deviceID}/data_terkini`, `devices/{deviceID}/desired`, `devices/{deviceID}/riwayat`, dan `devices/{deviceID}/status_pompa`; ID perangkat pada ekspor adalah `ESP32_Gateway`. Jarak sensor hanya ditampilkan saat `sensor_air_valid` dan `data_air_terbaru` bernilai true. Halaman Riwayat meminta hingga 50 catatan per halaman dari Firebase, diurutkan dengan key Realtime Database dan dinavigasi menggunakan cursor. Dashboard menggambar titik tinggi air pada 24 jam terakhir dan menampilkan lima aktivitas terbaru. Status pompa dibaca dari `data_terkini.pompa_menyala`, dengan `status_pompa.pompa_menyala` sebagai cadangan. Nilai mode saat ini dan batas pompa otomatis dibaca dari `status_pompa`.

Kontrol perangkat menggunakan struktur `desired` yang diekspor Firebase: mode otomatis/manual ditulis ke `desired.autoMode`, status relay manual ke `desired.relayOn`, dan setiap perintah menyertakan `desired.updatedAtMs`. Update dilakukan dengan PATCH agar field lain tidak tertimpa. Mode relay hanya bisa diubah setelah perangkat melaporkan mode `MANUAL`; setelah pengiriman, tombol menunggu `status_pompa.waktu_update_server` yang lebih baru dan status mode/relay sesuai target. Backend memerlukan kredensial autentikasi Firebase dengan izin `.write`; akses baca anonim tidak pernah digunakan untuk menulis.

Dashboard dan Riwayat membuka WebSocket terautentikasi ke backend. Backend meneruskan Firebase Realtime Database streaming event untuk `data_terkini`, `status_pompa`, dan satu catatan riwayat terbaru; token Firebase tetap berada di server.

Tambahkan ID `ESP32_Gateway` pada petak di Beranda agar aplikasi membaca dan mengontrol perangkat ini.

Saat startup, aplikasi memuat `.env` dari direktori project tanpa menimpa environment variable yang sudah disetel. Untuk baca tanpa autentikasi, aktifkan opsi anonim:

```dotenv
ICARE_FIREBASE_DATABASE_URL=https://<project>-default-rtdb.<region>.firebasedatabase.app
ICARE_FIREBASE_ANONYMOUS_READ=true
```

Mode anonim tidak mengirim API key atau token; Firebase Realtime Database Rules harus mengizinkan `.read: true` pada path `devices/ESP32_Gateway`. API key hanya diperlukan untuk alur autentikasi Firebase, bukan untuk baca REST publik. Baca publik berarti siapa pun yang mengetahui URL dapat mengambil data sensor pada path tersebut. Pertahankan `.write` tetap dibatasi dan jangan membuka akses tulis publik. File `.env` diabaikan Git.

### Rules dibatasi UID (cara yang dipakai project ini)

Isi file `.env` di direktori kerja server:

```dotenv
ICARE_FIREBASE_API_KEY=<Web API key>
ICARE_FIREBASE_EMAIL=<email akun Firebase Auth dengan UID yang diizinkan rules>
ICARE_FIREBASE_PASSWORD=<password akun tersebut>
ICARE_DEFAULT_DEVICE_ID=ESP32_Gateway
ICARE_SUPER_ADMIN_EMAIL=web@icare.local
```

Backend login ke Firebase Auth (email/password) di sisi server, menyimpan ID token di memori, lalu memperbaruinya otomatis dengan refresh token. Kredensial tidak pernah dikirim ke browser. `ICARE_DEFAULT_DEVICE_ID` membuat petak tanpa ID perangkat otomatis membaca perangkat tersebut sehingga data demo tidak tampil.

Jika memakai rules yang membatasi UID, jangan aktifkan mode anonim: isi `ICARE_FIREBASE_AUTH_TOKEN` dengan Firebase ID token yang masih berlaku, atau gunakan pasangan API key dan refresh token dari akun dengan UID yang diizinkan.

Super admin ditentukan oleh `ICARE_SUPER_ADMIN_EMAIL`; jika tidak disetel, defaultnya `web@icare.local`. Atur variabel ini ke email akun Firebase yang menjadi satu-satunya super admin. Akun baru dipasang sebagai `user` dan hanya super admin yang dapat menambah petak melalui halaman Profil.

Profil dan petak disimpan di `/users/{uid}`. Approval dicatat di `/approval_history`. Gabungkan aturan berikut ke root Realtime Database Rules yang sudah ada; jangan mengganti aturan `devices` yang sekarang. Email akun server (`ICARE_FIREBASE_EMAIL`) harus sama dengan email super admin karena server memakai akun tersebut untuk membaca dan menulis profil:

```json
{
  "name": "Nama pengguna",
  "email": "user@example.com",
  "phone": "08xxxxxxxxxx",
  "role": "user",
  "approval_status": "pending",
  "created_at_ms": 1795079698126,
  "petaks": {
    "Petak A": {
      "device_id": "ESP32_Gateway"
    }
  }
}
```

Password hanya disimpan oleh Firebase Authentication dan tidak ditulis ke Realtime Database.

```json
"users": {
  ".read": "auth != null && auth.token.email === 'web@icare.local'",
  ".write": "auth != null && auth.token.email === 'web@icare.local'",
  "$uid": {
    ".read": "auth != null && auth.uid === $uid"
  }
},
"approval_history": {
  ".read": "auth != null && auth.token.email === 'web@icare.local'",
  ".write": "auth != null && auth.token.email === 'web@icare.local'"
}
```

Ganti `web@icare.local` jika `ICARE_SUPER_ADMIN_EMAIL` diubah. Dengan aturan ini, akun hanya dapat membaca profilnya sendiri; penulisan profil/petak dan riwayat persetujuan dilakukan oleh backend yang masuk menggunakan akun super admin. Petak lama yang masih ada di SQLite tidak otomatis dipindah atau dihapus.

### Persetujuan akun dan reset kata sandi

Fitur menolak akun dan reset kata sandi membutuhkan Firebase service-account JSON dengan izin Firebase Authentication Admin. Simpan file tersebut di server di luar repository, batasi izin file, lalu setel path-nya:

```dotenv
ICARE_FIREBASE_ADMIN_CREDENTIALS_FILE=C:\secure\icare-firebase-admin.json
```

Jangan commit atau mengirim service-account key melalui chat. Service account harus berasal dari project yang sama dengan Firebase Authentication pengguna.

Untuk mengirim kode reset, atur SMTP STARTTLS (umumnya port 587):

```dotenv
ICARE_SMTP_HOST=smtp.example.com
ICARE_SMTP_PORT=587
ICARE_SMTP_USERNAME=<akun-smtp>
ICARE_SMTP_PASSWORD=<kata-sandi-atau-app-password>
ICARE_SMTP_FROM=iCare <no-reply@example.com>
```

Jika SMTP tidak mendukung STARTTLS, pengiriman ditolak. Kode berlaku 10 menit, dibatasi lima percobaan, dan permintaan ulang memiliki jeda satu menit. Kode disimpan sebagai hash bersalt di SQLite dan dikonsumsi setelah Firebase mengubah kata sandi. Tanpa konfigurasi Firebase Admin/SMTP, halaman reset menjelaskan layanan mana yang belum siap.

Atur `ICARE_SUPER_ADMIN_EMAIL` dan aturan Realtime Database sesuai akun admin Anda. Isi Syarat & Ketentuan/Kebijakan Privasi saat ini merupakan ringkasan operasional prototipe; tinjau dan sesuaikan sebelum dijadikan dokumen hukum resmi.

Setiap akun baru perlu mendapat petak dari super admin dengan ID perangkat Firebase yang benar. Jika belum ada petak/perangkat, dashboard menampilkan status menunggu dan tidak menampilkan fixture sensor seolah-olah data realtime.

## Pemeriksaan

```powershell
go test ./...
```
