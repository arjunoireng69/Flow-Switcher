# Flow Studio Multi Akun

Aplikasi desktop Windows native berbasis **Golang + Wails v2 + `chromedp`** untuk mengelola **banyak akun Google Flow** dalam satu workspace yang bersih dan cepat. Dirancang khusus untuk produksi video Image-to-Video secara paralel dengan optimasi kredit otomatis.

> **Panduan Lengkap Pengguna (PDF):** Lihat [docs/Panduan-Flow-Studio.pdf](docs/Panduan-Flow-Studio.pdf) untuk tutorial langkah demi langkah mulai dari daftar akun, arti setiap ikon, pengaturan Gemini AI, hingga video tersimpan rapi.

---

## Fitur Utama

- **Multi-Akun & Auto-Switch Kredit**
  - Kelola puluhan akun Google Flow dalam satu dashboard, otomatis terurut **A–Z**.
  - Sync saldo kredit dan tanggal reset real-time dengan format seragam (`Resets on DD Mon at HH:MM`).
  - Pindah akun otomatis saat saldo kredit akun aktif sudah tidak mencukupi.
- **Deteksi Otomatis Akun Pro vs Non-Pro (Hemat 11 Kredit)**
  - **Akun Google AI Pro / Ultra:** otomatis memakai workflow hemat **11 kredit/video** — render `Omni 1.2 Flash` (`360p` · `10 cr` · `10 Dtk` · `x1`) lalu unduh opsi **`720p Resolusi ditingkatkan (+1 kredit)`**.
  - **Akun Non-Pro / Gratis:** otomatis terdeteksi dan dialihkan ke preset **Omni 1.2 Flash Native `720p` (`30 cr`)** + unduh `720p Ukuran asli` agar render tetap berjalan lancar tanpa error.
- **5 Kartu Render Paralel (`1x` / `2x` / `3x` / `5x`)**
  - Jalankan hingga **5 render sekaligus** pada akun berbeda secara bersamaan (1 akun = 1 worker Chrome agar sesi aman).
  - Tersedia 2 mode: **Otomatis · Auto-Switch** (sistem memilihkan akun terbaik) dan **Manual · Per Akun** (pilih akun spesifik di tiap kartu).
  - **Auto-Resume:** jika ada kartu gagal atau proses berhenti di tengah jalan, klik **Generate All** lagi hanya akan melanjutkan kartu yang belum selesai & belum tersimpan.
- **Integrasi Gemini Vision AI**
  - Mode **Auto AI** membuat prompt sinematik/UGC langsung dari gambar produk menggunakan API Key Gemini Anda sendiri (`gemini-3.5-flash-lite`).
  - Deteksi **Nama Produk** otomatis dari gambar sehingga nama produk ikut terinjeksi ke prompt dan nama file hasil video.
- **Penamaan File & Urutan Folder Rapi**
  - Video tersimpan otomatis dengan nomor urut `01. Nama Produk.mp4`, `02. ...`, dan nomor urut otomatis melanjutkan dari angka terakhir di folder download.
  - Timestamp file diselaraskan agar Windows Explorer menampilkan urutan `01, 02, 03, 04, 05` secara konsisten baik disortir berdasarkan *Name* maupun *Date Modified*.
  - Nomor urut kartu yang sempat gagal dipertahankan saat retry agar tidak melompat.
- **Live Terminal & Laporan Kredit**
  - Pantau progres render tiap kartu secara real-time, lengkap dengan catatan `[KREDIT]` terpakai per video dan `[RINGKASAN KREDIT]` di akhir batch.
- **100% Lokal & Privat**
  - Tidak ada server pusat. Semua profil login Chrome, daftar akun, API Key Gemini, dan pengaturan disimpan lokal di `%APPDATA%\FlowStudio` pada PC masing-masing pengguna.

---

## Persyaratan Sistem

- **OS:** Windows 10 atau Windows 11 (64-bit)
- **Browser:** [Google Chrome](https://www.google.com/chrome/) terinstall
- **Runtime:** Microsoft Edge WebView2 (sudah terinstall bawaan di Windows 10/11 modern)
- **Akun:** Minimal 1 akun Google yang memiliki akses ke [Google Flow](https://labs.google/fx/tools/flow)
- **Opsional:** API Key gratis/berbayar dari [Google AI Studio](https://aistudio.google.com/apikey) untuk fitur **Auto Prompt AI** & deteksi nama produk otomatis

---

## Cara Menggunakan (`FlowStudio.exe`)

1. Unduh file **`FlowStudio.exe`** (dari halaman **Releases** atau hasil `wails build`).
2. Simpan `FlowStudio.exe` di folder biasa yang mudah diakses, misalnya `D:\FlowStudio\FlowStudio.exe` atau `Documents\FlowStudio\FlowStudio.exe` *(hindari menaruh langsung di `C:\Program Files\` agar folder `downloads` dan `config` bisa dibuat tanpa izin Administrator)*.
3. Klik dua kali `FlowStudio.exe`.
4. Ikuti panduan lengkap di [docs/Panduan-Flow-Studio.pdf](docs/Panduan-Flow-Studio.pdf) mulai dari login akun, pengaturan default, hingga render video paralel.

---

## Keamanan, SmartScreen & Antivirus (FAQ)

### Apakah `FlowStudio.exe` aman digunakan?
**Ya, 100% aman.** Aplikasi ini open-source (seluruh kode sumber dapat diperiksa langsung di repository ini) dan berjalan sepenuhnya secara lokal tanpa mengirim akun, cookie, atau API Key Anda ke server pihak ketiga mana pun.

### Kenapa muncul peringatan Windows SmartScreen atau terdeteksi Antivirus?
Karena `FlowStudio.exe` adalah aplikasi indie berbasis Go + Wails yang **belum ditandatangani sertifikat Code Signing berbayar**, dan menggunakan fitur otomasi browser (`chromedp`). Sebagian antivirus (Windows Defender, Avast, AVG, Smadav, dll.) kadang memberi peringatan *false positive*.

### Apakah Antivirus harus dimatikan?
**TIDAK perlu mematikan antivirus secara keseluruhan.** Cukup lakukan langkah aman berikut:
1. **Jika muncul popup biru Windows SmartScreen ("Windows protected your PC"):**
   - Klik **`More info`** → lalu klik **`Run anyway`**.
2. **Jika antivirus menahan/mengkarantina file (False Positive):**
   - Buka **Windows Security** → **Virus & threat protection** → **Manage settings**.
   - Scroll ke bawah ke bagian **Exclusions (Pengecualian)** → klik **Add or remove exclusions**.
   - Pilih **+ Add an exclusion** → **Folder** → pilih folder tempat Anda menyimpan `FlowStudio.exe` (misal `D:\FlowStudio`).
   - Dengan cara ini, antivirus tetap aktif melindungi PC Anda, sementara folder Flow Studio diizinkan berjalan lancar.
3. **Ingin 100% yakin?** Anda dapat mem-build `.exe` sendiri langsung dari kode sumber di repository ini menggunakan perintah `wails build` di bawah.

---

## Build dari Source Code (Untuk Developer)

Pastikan sudah terinstall **Go 1.24+** dan **Wails CLI v2** (`go install github.com/wailsapp/wails/v2/cmd/wails@latest`).

### Jalankan Mode Development (Live Reload)
```cmd
git clone https://github.com/arjunoireng69/Flow-Switcher.git
cd Flow-Switcher
wails dev
```

### Build Menjadi 1 File `.exe` Production
```cmd
wails build
```
File executable standalone akan terbentuk di `build\bin\FlowStudio.exe`.

### Jalankan Unit Test
```cmd
go test ./internal -v
```

---

## Dukungan / Donasi untuk Ngopi

Apabila tools **Flow Studio Multi Akun** ini bermanfaat dan membantu mempercepat produksi video Anda, dukungan ngopi sangat berarti untuk pemeliharaan dan pengembangan fitur berikutnya. Anda juga bisa mendukung dengan memberikan **Star** di repository GitHub ini.
