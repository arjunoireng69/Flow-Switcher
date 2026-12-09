# Flow Studio — DESIGN.md

## Product Character
Flow Studio is a minimalist Windows desktop workspace for multi-account Google Flow video production. Instead of cramming 16+ accounts, prompt settings, Flow defaults, and 5 cards into one crowded screen, the interface uses a simple top-level menu with focused sub-views so every screen has generous whitespace and one clear job.

## Navigation Hierarchy (Simple Menu + Sub-Menus)
- **Top Bar (`52px`, never overflows):**
  - Left: `Flow Studio` + 3 primary menu items: **`Home`**, **`Akun`**, **`Studio`**.
  - Right: `Live | Demo` switch, `Folder`, `Settings`.
- **1. `Home` (Minimalist 2-Card Hub):**
  - Left Card — **Akun Flow:** real count of active accounts & total credits, clean 5-account preview list, `Sync`, `+ Akun`, and `Kelola Semua Akun`.
  - Right Card — **Studio Render:** active prompt summary (`Manual` / `Auto AI`), active Flow default specs (`Omni 1.2 Flash · 360p → 720p · 11 cr`), quick edit link, and two direct entry cards: **Render Otomatis (Auto-Switch)** and **Render Manual (Per Akun)**.
- **2. `Akun` (Dedicated Multi-Account Manager):**
  - Search bar + `Sync Semua` + `+ Tambah Akun` + spacious responsive multi-column grid built to handle 16–50+ accounts comfortably.
- **3. `Studio` (3 Clean Sub-Tabs):**
  - **Sub-Tab 1: `Otomatis (Auto-Switch)`** — single-row action bar (`Upload 1–5 Gambar`, `Paralel 1x/2x/3x/5x`, `Auto Prompt AI`, `Generate All`) + full-height **5-card grid** visible without clipping.
  - **Sub-Tab 2: `Manual (Per Akun)`** — full-height **5-card grid** with inline per-card Flow account selector for 1-by-1 uploads and targeted renders.
  - **Sub-Tab 3: `Prompt & Default Flow`** — dedicated 2-column setup for Master Prompt (`Manual | Auto AI Gemini`) and locked Google Flow defaults (SS 1 + SS 2).
- **Bottom Log Strip (`34px` collapsed by default):**
  - Shows live worker status + latest log message in one line; expands to 180px on click.

## Visual Tokens (`:root`)
Dark neutral studio theme, flat matte surfaces, custom thin dark scrollbars, zero decorative gradients, zero glow-everywhere, zero pulsing dots, `tabular-nums` for all numeric counts.

```css
:root {
  --bg: #0c0e12;
  --surface-1: #13161c;
  --surface-2: #191d25;
  --surface-3: #212733;
  --border: #252b36;
  --border-strong: #343d4d;
  --text-primary: #eef1f6;
  --text-secondary: #9aa4b4;
  --text-muted: #6c7688;
  --accent: #3b82f6;
  --accent-hover: #2563eb;
  --accent-subtle: rgba(59, 130, 246, 0.14);
  --success: #22c55e;
  --success-subtle: rgba(34, 197, 94, 0.12);
  --warning: #f59e0b;
  --warning-subtle: rgba(245, 158, 11, 0.12);
  --danger: #ef4444;
  --danger-subtle: rgba(239, 68, 68, 0.12);
  --radius-sm: 6px;
  --radius-md: 8px;
  --radius-lg: 10px;
}
```
