# Flow Studio — Go + Wails Multi-Account Video Dashboard

Aplikasi desktop Windows native berbasis **Golang + Wails v2 + `chromedp`** untuk mengelola **multi-akun Google Flow** dalam satu dashboard, lengkap dengan **5 kartu Image-to-Video**, antrean otomatis bergantian maupun manual per kartu, serta auto/manual download.

## Cara Menjalankan (Live Reload seperti Wails App lain)
Buka CMD di folder `C:\Flow Automation`, lalu jalankan:

```cmd
cd "C:\Flow Automation"
wails dev
```

Aplikasi desktop langsung terbuka dan **auto-reload** tiap kali file di `frontend/dist/` atau `.go` diubah!

## Build jadi 1 File `.exe`
```cmd
wails build
```
Hasil executable ada di `build\bin\FlowStudio.exe`.
