(() => {
  const state = {
    accounts: [],
    activeAccountId: '',
    cards: [],
    settings: {},
    queue: { isRunning: false, currentSlot: 0, runningSlots: [], pendingSlots: [], accountWorkers: {} },
    presets: [],
    flowConfig: {},
    logs: [],
    detectedChrome: '',
    upscaler: { ffmpegReady: false, realEsrganReady: false, toolsDir: '' }
  };

  let currentNav = 'home'; // 'home' | 'dashboard' | 'accounts' | 'studio'
  let studioSubTab = 'auto'; // 'auto' | 'manual' | 'setup'
  let accSearchQuery = '';
  let focusedSlot = null;
  let previewSlot = null;
  let masterPromptTimer = null;
  let promptEditing = false;
  let promptModeInitialized = false;
  const overrideTimers = new Map();
  const pendingProductSlots = new Map(); // slot -> latest unsaved productName
  const pendingPromptSlots = new Map();  // slot -> latest unsaved promptOverride
  const productEditSeq = new Map();      // slot -> monotonic edit counter
  const promptEditSeq = new Map();       // slot -> monotonic edit counter

  async function flushProductSave(slot) {
    slot = Number(slot);
    clearTimeout(overrideTimers.get(`prod-${slot}`));
    overrideTimers.delete(`prod-${slot}`);
    if (!pendingProductSlots.has(slot)) return;
    const val = pendingProductSlots.get(slot);
    const seq = productEditSeq.get(slot) || 0;
    if (typeof App().UpdateCardProductName !== 'function') {
      pendingProductSlots.delete(slot);
      return;
    }
    try {
      const updated = await App().UpdateCardProductName(slot, val);
      if ((productEditSeq.get(slot) || 0) === seq) {
        pendingProductSlots.delete(slot);
        if (updated) {
          const idx = (state.cards || []).findIndex((c) => c.slot === slot);
          if (idx !== -1) state.cards[idx] = updated;
        }
      }
    } catch {
      if ((productEditSeq.get(slot) || 0) === seq) {
        pendingProductSlots.delete(slot);
      }
    }
  }

  async function flushPromptSave(slot) {
    slot = Number(slot);
    clearTimeout(overrideTimers.get(slot));
    overrideTimers.delete(slot);
    if (!pendingPromptSlots.has(slot)) return;
    const val = pendingPromptSlots.get(slot);
    const seq = promptEditSeq.get(slot) || 0;
    try {
      const updated = await App().UpdateCardPromptOverride(slot, val);
      if ((promptEditSeq.get(slot) || 0) === seq) {
        pendingPromptSlots.delete(slot);
        if (updated) {
          const idx = (state.cards || []).findIndex((c) => c.slot === slot);
          if (idx !== -1) state.cards[idx] = updated;
        }
      }
    } catch {
      if ((promptEditSeq.get(slot) || 0) === seq) {
        pendingPromptSlots.delete(slot);
      }
    }
  }

  async function flushAllPendingCardEdits() {
    for (const c of state.cards || []) {
      const inp = getDomProductInput(c.slot);
      if (inp && inp.value.trim() !== String(c.productName || '').trim()) {
        pendingProductSlots.set(c.slot, inp.value);
        productEditSeq.set(c.slot, (productEditSeq.get(c.slot) || 0) + 1);
      }
    }
    const prodSlots = Array.from(pendingProductSlots.keys());
    const promptSlots = Array.from(pendingPromptSlots.keys());
    await Promise.all([
      ...prodSlots.map((s) => flushProductSave(s)),
      ...promptSlots.map((s) => flushPromptSave(s))
    ]);
  }

  function getDomProductInput(slot) {
    return document.querySelector(`.scene-card[data-slot="${Number(slot)}"] [data-role="card-product"]`);
  }

  function setFocusedCardVisual(slot) {
    focusedSlot = slot ? Number(slot) : null;
    document.querySelectorAll('.scene-card').forEach((c) => {
      c.classList.toggle('focused-paste', focusedSlot !== null && Number(c.dataset.slot) === focusedSlot);
    });
  }

  function focusCardImageZone(slot) {
    slot = Number(slot);
    setFocusedCardVisual(slot);
    const cardEl = document.querySelector(`.scene-card[data-slot="${slot}"]`);
    cardEl?.scrollIntoView({ behavior: 'smooth', block: 'nearest' });
    const dz = cardEl?.querySelector('[data-role="drop-zone"]');
    if (dz) dz.focus({ preventScroll: true });
  }

  function focusCardProductInput(slot) {
    slot = Number(slot);
    setFocusedCardVisual(slot);
    const cardEl = document.querySelector(`.scene-card[data-slot="${slot}"]`);
    cardEl?.scrollIntoView({ behavior: 'smooth', block: 'nearest' });
    const inp = getDomProductInput(slot);
    if (inp) {
      inp.focus({ preventScroll: true });
      if (inp.value) {
        try {
          inp.setSelectionRange(0, inp.value.length);
        } catch {}
      }
    }
  }

  function findNextEmptyCardSlot(afterSlot) {
    const cards = state.cards || [];
    const cur = Number(afterSlot) || 0;
    const ahead = cards.find((c) => c.slot > cur && !c.imageUrl);
    if (ahead) return ahead.slot;
    const anyEmpty = cards.find((c) => c.slot !== cur && !c.imageUrl);
    return anyEmpty ? anyEmpty.slot : null;
  }

  function focusFirstEmptyCardProduct() {
    const firstEmpty = (state.cards || []).find((c) => !c.imageUrl);
    if (firstEmpty) {
      focusCardProductInput(firstEmpty.slot);
    }
  }

  // Merge an incoming card from backend without EVER clobbering user-typed product names or prompts!
  function mergeIncomingCard(c) {
    if (!c) return c;
    const merged = { ...c };
    const slot = Number(c.slot);
    const prodInp = getDomProductInput(slot);
    const domProdVal = prodInp ? prodInp.value : '';

    if (pendingProductSlots.has(slot)) {
      merged.productName = pendingProductSlots.get(slot);
    } else if (!String(merged.productName || '').trim() && domProdVal.trim()) {
      // User already typed/pasted a product name (even before uploading the image!) -> NEVER wipe it! Re-sync to backend!
      merged.productName = domProdVal;
      pendingProductSlots.set(slot, domProdVal);
      productEditSeq.set(slot, (productEditSeq.get(slot) || 0) + 1);
      setTimeout(() => {
        void flushProductSave(slot);
      }, 50);
    }

    if (pendingPromptSlots.has(slot)) {
      merged.promptOverride = pendingPromptSlots.get(slot);
    }

    const effectiveProd = String(merged.productName || '').trim();
    if (pendingProductSlots.has(slot) || pendingPromptSlots.has(slot) || effectiveProd) {
      const base =
        merged.promptOverride && merged.promptOverride.trim()
          ? merged.promptOverride
          : state.settings.masterPrompt || '';
      if (!merged.promptOverride || !merged.promptOverride.trim() || pendingProductSlots.has(slot) || pendingPromptSlots.has(slot)) {
        merged.prompt = injectProductIntoPrompt(base, effectiveProd);
      }
    }
    return merged;
  }

  function clearPendingCardEdit(slot, clearDom = false) {
    slot = Number(slot);
    clearTimeout(overrideTimers.get(`prod-${slot}`));
    overrideTimers.delete(`prod-${slot}`);
    clearTimeout(overrideTimers.get(slot));
    overrideTimers.delete(slot);
    pendingProductSlots.delete(slot);
    pendingPromptSlots.delete(slot);
    productEditSeq.set(slot, (productEditSeq.get(slot) || 0) + 1);
    promptEditSeq.set(slot, (promptEditSeq.get(slot) || 0) + 1);
    if (clearDom) {
      const prodInp = getDomProductInput(slot);
      if (prodInp) prodInp.value = '';
    }
  }

  function App() {
    return window.go.main.App;
  }

  function escapeHtml(str) {
    return String(str ?? '')
      .replace(/&/g, '&amp;')
      .replace(/</g, '&lt;')
      .replace(/>/g, '&gt;')
      .replace(/"/g, '&quot;')
      .replace(/'/g, '&#39;');
  }

  function errMsg(err) {
    if (!err) return 'Terjadi kesalahan.';
    if (typeof err === 'string') return err;
    return err.message || String(err);
  }

  function toast(message, type = 'info') {
    const stack = document.getElementById('toastStack');
    if (!stack) return;
    const el = document.createElement('div');
    el.className = `toast toast-${type}`;
    el.textContent = message;
    stack.appendChild(el);
    setTimeout(() => el.remove(), 3400);
  }

  function fileToBase64(file) {
    return new Promise((resolve, reject) => {
      const reader = new FileReader();
      reader.onload = () => resolve(String(reader.result || ''));
      reader.onerror = () => reject(new Error('Gagal membaca file gambar'));
      reader.readAsDataURL(file);
    });
  }

  // --- Navigation & Sub-Tabs ---
  function setNav(nav) {
    currentNav = nav;
    document.querySelectorAll('[data-nav]').forEach((b) => {
      b.classList.toggle('active', b.dataset.nav === nav);
    });
    document.getElementById('viewHome')?.classList.toggle('hidden', nav !== 'home');
    document.getElementById('viewDashboard')?.classList.toggle('hidden', nav !== 'dashboard');
    document.getElementById('viewAccounts')?.classList.toggle('hidden', nav !== 'accounts');
    document.getElementById('viewStudio')?.classList.toggle('hidden', nav !== 'studio');

    if (nav === 'home' || nav === 'dashboard') renderHomeHub();
    if (nav === 'accounts') renderAccountsPage();
    if (nav === 'studio') {
      applyStudioSubTabUI();
      patchCardsInPlace();
      updateBatchBar();
      if (studioSubTab !== 'setup') {
        setTimeout(() => {
          const ae = document.activeElement;
          if (!ae || ae === document.body || !document.getElementById('cardsGrid')?.contains(ae)) {
            focusFirstEmptyCardProduct();
          }
        }, 40);
      }
    }
  }

  async function openStudioTab(tab, persistMode = true) {
    studioSubTab = tab;
    if (persistMode && (tab === 'auto' || tab === 'manual') && state.settings.renderMode !== tab) {
      await patchSettings({ renderMode: tab });
    }
    setNav('studio');
    applyStudioSubTabUI();
    patchCardsInPlace();
    updateBatchBar();
  }

  function applyStudioSubTabUI() {
    document.querySelectorAll('[data-subtab]').forEach((b) => {
      b.classList.toggle('active', b.dataset.subtab === studioSubTab);
    });
    const isSetup = studioSubTab === 'setup';
    document.getElementById('paneCards')?.classList.toggle('hidden', isSetup);
    document.getElementById('paneSetup')?.classList.toggle('hidden', !isSetup);

    const hintEl = document.getElementById('stripModeHint');
    if (hintEl) {
      hintEl.textContent =
        studioSubTab === 'manual'
          ? 'Mode Manual: pilih akun di tiap kartu, upload satu per satu, lalu Generate'
          : 'Auto-Switch mengikuti kredit · Drop 1–10 gambar atau Paste Ctrl+V';
    }
  }

  // --- Bootstrap ---
  async function init() {
    const boot = await App().GetState();
    applyBootstrap(boot);
    bindEvents();
    bindWailsEvents();
  }

  function sortAccountsAlpha(list) {
    return [...(list || [])].sort((a, b) => {
      const ka = (a.email || a.name || '').trim().toLowerCase();
      const kb = (b.email || b.name || '').trim().toLowerCase();
      return ka.localeCompare(kb, undefined, { sensitivity: 'base', numeric: true });
    });
  }

  function applyBootstrap(boot) {
    state.accounts = sortAccountsAlpha(boot.accounts);
    state.activeAccountId = boot.activeAccountId || '';
    state.cards = boot.cards || [];
    state.settings = boot.settings || {};
    state.queue = boot.queue || { isRunning: false, currentSlot: 0, runningSlots: [], pendingSlots: [], accountWorkers: {} };
    state.presets = boot.presets || [];
    state.flowConfig = boot.flowConfig || {};
    state.logs = boot.logs || [];
    state.detectedChrome = boot.detectedChrome || '';
    state.upscaler = boot.upscaler || { ffmpegReady: false, realEsrganReady: false, toolsDir: '' };

    studioSubTab = state.settings.renderMode === 'manual' ? 'manual' : 'auto';

    populateModelDropdown();
    syncControlsFromSettings();
    renderUpscalerStatus();
    renderCardsGridInitial();
    renderHomeHub();
    renderAccountsPage();
    patchCardsInPlace();
    updateBatchBar();
    renderTerminal();
    setNav('home');
  }

  function bindWailsEvents() {
    if (!window.runtime || !window.runtime.EventsOn) return;
    window.runtime.EventsOn('upscaler', (st) => {
      state.upscaler = st || { ffmpegReady: false, realEsrganReady: false };
      renderUpscalerStatus();
    });
    window.runtime.EventsOn('accounts', (accounts) => {
      state.accounts = sortAccountsAlpha(accounts);
      renderHomeHub();
      renderAccountsPage();
      patchCardsInPlace();
      updateBatchBar();
    });
    window.runtime.EventsOn('active_account', (id) => {
      state.activeAccountId = id || '';
      renderHomeHub();
      renderAccountsPage();
    });
    window.runtime.EventsOn('cards', (cards) => {
      const incoming = cards || [];
      // Preserve any in-flight/unsaved local productName or promptOverride edits so background events NEVER wipe other cards!
      state.cards = incoming.map((c) => mergeIncomingCard(c));
      patchCardsInPlace();
      renderHomeHub();
      renderAccountsPage();
      updateBatchBar();
    });
    window.runtime.EventsOn('settings', (settings) => {
      state.settings = settings || {};
      syncControlsFromSettings();
      renderHomeHub();
      patchCardsInPlace();
      updateBatchBar();
    });
    window.runtime.EventsOn('queue', (queue) => {
      state.queue = queue || { isRunning: false, currentSlot: 0, runningSlots: [], pendingSlots: [], accountWorkers: {} };
      renderHomeHub();
      renderAccountsPage();
      updateBatchBar();
      renderTerminal();
    });
    window.runtime.EventsOn('log', (entry) => {
      if (!entry) return;
      state.logs.unshift(entry);
      if (state.logs.length > 80) state.logs.length = 80;
      renderTerminal();
    });
    window.runtime.EventsOn('login_success', (info) => {
      const cr = info?.credits !== null && info?.credits !== undefined ? ` · ${info.credits} kredit` : '';
      const rst = info?.resetInfo ? ` (${info.resetInfo})` : '';
      toast(`Login "${info?.name || 'Akun'}" berhasil${cr}${rst}.`, 'success');
    });
    window.runtime.EventsOn('auto_download', (info) => {
      if (info) toast(`Kartu ${info.slot} tersimpan: ${info.fileName}`, 'success');
    });
  }

  // --- Presets & Settings Sync ---
  function getPreset(modelId) {
    return (state.presets || []).find((m) => m.id === modelId) || (state.presets || [])[0];
  }

  function populateModelDropdown() {
    const sel = document.getElementById('selModel');
    if (!sel) return;
    sel.innerHTML = (state.presets || [])
      .map((m) => `<option value="${escapeHtml(m.id)}">${escapeHtml(m.label)}</option>`)
      .join('');
  }

  function updatePromptToolbarUI() {
    const mp = document.getElementById('masterPrompt');
    const badge = document.getElementById('promptStatusBadge');
    const btnEdit = document.getElementById('btnPromptEdit');
    const btnSave = document.getElementById('btnPromptSave');
    if (!mp) return;
    mp.readOnly = !promptEditing;
    if (badge) {
      badge.textContent = promptEditing ? 'Mode Edit' : 'Tersimpan';
      badge.classList.toggle('editing', promptEditing);
    }
    if (btnEdit) btnEdit.disabled = promptEditing;
    if (btnSave) btnSave.disabled = !promptEditing;
  }

  function injectProductIntoPrompt(basePrompt, productName) {
    const p = String(basePrompt || '').trim();
    const prod = String(productName || '').trim();
    if (!prod || !p) return p;
    if (/\{(?:produk|product)\}|\[(?:produk|product)\]/i.test(p)) {
      return p.replace(/\{(?:produk|product)\}|\[(?:produk|product)\]/gi, prod);
    }
    if (p.toLowerCase().includes(prod.toLowerCase())) {
      return p;
    }
    if (/\bthe exact product\b/i.test(p)) {
      return p.replace(/\bthe exact product\b/i, `the exact ${prod} product`);
    }
    if (/\bproduk ini\b/i.test(p)) {
      return p.replace(/\bproduk ini\b/i, `produk ${prod} ini`);
    }
    return `Product: ${prod}. ${p}`;
  }

  function syncMasterPromptPreviewToCards(val) {
    for (const card of state.cards || []) {
      if (!card.promptOverride || !card.promptOverride.trim()) {
        const ta = document.querySelector(`.scene-card[data-slot="${card.slot}"] [data-role="card-prompt"]`);
        if (ta && document.activeElement !== ta) {
          ta.value = injectProductIntoPrompt(val, card.productName);
          ta.placeholder = val || 'Isi prompt utama di sub-tab Prompt & Default Flow...';
        }
      }
    }
  }

  function renderUpscalerStatus() {
    const u = state.upscaler || {};
    const dotFF = document.getElementById('dotFFmpeg');
    const lblFF = document.getElementById('lblFFmpegStatus');
    const btnFF = document.getElementById('btnInstallFFmpeg');
    if (dotFF) dotFF.classList.toggle('ready', Boolean(u.ffmpegReady));
    if (lblFF) lblFF.textContent = u.ffmpegReady ? 'FFmpeg: Siap' : 'FFmpeg: Belum terpasang';
    if (btnFF) btnFF.classList.toggle('hidden', Boolean(u.ffmpegReady));

    const dotAI = document.getElementById('dotRealESRGAN');
    const lblAI = document.getElementById('lblRealESRGANStatus');
    const btnAI = document.getElementById('btnInstallRealESRGAN');
    if (dotAI) dotAI.classList.toggle('ready', Boolean(u.realEsrganReady));
    if (lblAI) lblAI.textContent = u.realEsrganReady ? 'AI Real-ESRGAN: Siap' : 'AI Real-ESRGAN: Belum';
    if (btnAI) btnAI.classList.toggle('hidden', Boolean(u.realEsrganReady));
  }

  function syncControlsFromSettings() {
    const s = state.settings || {};
    const setTxt = (id, v) => {
      const el = document.getElementById(id);
      if (el) el.textContent = v;
    };

    // Execution Mode (Live | Demo)
    document.querySelectorAll('[data-mode]').forEach((b) => {
      b.classList.toggle('active', b.dataset.mode === (s.mode || 'live'));
    });

    // Max Parallel (1 | 2 | 3 | 5)
    const mpVal = Number(s.maxParallel) || 2;
    document.querySelectorAll('[data-parallel]').forEach((b) => {
      b.classList.toggle('active', Number(b.dataset.parallel) === mpVal);
    });

    // Studio toggles
    const showBrowser = document.getElementById('toggleShowBrowser');
    if (showBrowser) {
      showBrowser.checked = !Boolean(s.headlessGenerate);
      document.getElementById('pillShowBrowser')?.classList.toggle('on', showBrowser.checked);
      setTxt('showBrowserText', showBrowser.checked ? 'Browser: Tampil' : 'Browser: Bg');
    }

    const autoDl = document.getElementById('toggleAutoDownload');
    if (autoDl) {
      autoDl.checked = Boolean(s.autoDownload);
      document.getElementById('pillAutoDownload')?.classList.toggle('on', autoDl.checked);
      setTxt('autoDownloadText', autoDl.checked ? 'Auto Unduh: ON' : 'Unduh: Manual');
    }

    // Prompt source mode (Manual vs Auto Gemini AI)
    const promptMode = s.promptMode === 'gemini' ? 'gemini' : 'manual';
    document.querySelectorAll('[data-prompt-mode]').forEach((b) => {
      b.classList.toggle('active', b.dataset.promptMode === promptMode);
    });

    const gemRow = document.getElementById('geminiStatusRow');
    const gemBtn = document.getElementById('btnOpenGeminiSettings');
    const hasGemKey = Boolean(s.geminiApiKey && s.geminiApiKey.trim().length > 0);
    const styleMap = { ugc: 'UGC Affiliate', cinematic: 'Cinematic', minimalist: 'Minimalist', custom: 'Custom' };
    const langTxt = s.geminiLanguage === 'id' ? 'Indonesia' : 'English';
    const styleTxt = styleMap[s.geminiStyle] || 'UGC Affiliate';
    const modelTxt = s.geminiModel || 'gemini-3.5-flash-lite';

    if (gemRow) {
      gemRow.classList.toggle('hidden', promptMode !== 'gemini');
      gemRow.classList.toggle('ready', hasGemKey);
      gemRow.classList.toggle('missing', !hasGemKey);
    }
    setTxt(
      'geminiSummaryText',
      hasGemKey
        ? `${modelTxt} · ${langTxt} · ${styleTxt}${s.geminiAutoOnUpload ? ' · Auto saat upload' : ''}`
        : 'Gemini API Key belum diisi. Masukkan API Key di Settings.'
    );
    if (gemBtn) gemBtn.textContent = hasGemKey ? 'Ubah Setting' : 'Atur API Key';

    // Master prompt textarea
    const mp = document.getElementById('masterPrompt');
    if (mp) {
      if (!promptModeInitialized) {
        promptModeInitialized = true;
        promptEditing = !(s.masterPrompt && s.masterPrompt.trim().length > 0);
      }
      if (!promptEditing && document.activeElement !== mp) {
        mp.value = s.masterPrompt || '';
      }
      mp.placeholder =
        promptMode === 'gemini'
          ? 'Opsional (fallback): di mode Auto AI, setiap kartu otomatis dibuatkan prompt dari gambarnya via Gemini...'
          : 'Klik Tulis untuk mengetik atau paste prompt video, lalu Simpan agar otomatis masuk ke semua 10 kartu...';
      updatePromptToolbarUI();
    }

    // Flow Default Render Specs (SS 1 + SS 2)
    const modelId = s.defaultModel || 'omniflash-1.2';
    const preset = getPreset(modelId);
    const selModel = document.getElementById('selModel');
    if (selModel) selModel.value = preset ? preset.id : modelId;
    const selUp = document.getElementById('selLocalUpscale');
    if (selUp) selUp.value = s.localUpscaleMode || 'off';

    const srcMode = preset?.flowSourceMode || s.defaultSourceMode || 'Bahan';
    const dur = preset?.defaultDuration || s.defaultDuration || 10;
    const ratio = s.defaultAspectRatio === '16:9' ? '16:9' : '9:16';
    const ratioLabel = ratio === '16:9' ? 'Landscape 16:9' : 'Portrait 9:16';
    const renderRes = preset?.renderResolution || s.defaultRenderResolution || '360p';
    const dlRes = preset?.defaultResolution || s.defaultResolution || '720p';
    const isUpscale = preset ? Boolean(preset.downloadUpscale) : Boolean(s.defaultDownloadUpscale);
    const renderCr = preset?.renderCredits ?? s.defaultRenderCredits ?? 10;
    const dlCr = preset?.downloadCredits ?? s.defaultDownloadCredits ?? 0;
    const cr = preset?.defaultCredits || s.defaultCreditsCost || renderCr + dlCr;
    const outCnt = preset?.outputCount || s.defaultOutputCount || 1;
    const dlLabel = isUpscale
      ? (dlCr > 0 ? `Download: ${dlRes} Resolusi ditingkatkan (+${dlCr} kredit)` : `Download: ${dlRes} Resolusi ditingkatkan (gratis / 0 cr)`)
      : `Download: ${dlRes} Ukuran asli`;
    const crLabel = dlCr > 0 ? `${cr} kredit / video (${renderCr}+${dlCr})` : `${cr} kredit / video`;

    // Orientation switch buttons (9:16 Portrait | 16:9 Landscape)
    document.querySelectorAll('[data-aspect-ratio]').forEach((b) => {
      b.classList.toggle('active', b.dataset.aspectRatio === ratio);
    });

    // Studio Setup tab elements
    setTxt('specSourceMode', srcMode);
    setTxt('specRatio', ratioLabel);
    setTxt('specRenderRes', `Render ${renderRes} (${renderCr} cr)`);
    setTxt('specDuration', `${dur} Dtk`);
    setTxt('specOutput', `x${outCnt}`);
    document.getElementById('specDownloadWorkflow')?.classList.toggle('upscale', isUpscale);
    setTxt('specDownloadText', dlLabel);
    setTxt('renderSummaryBadge', crLabel);

    // Subnav shortcut pill
    const shortModel = (preset?.flowTextMatch?.[0] || preset?.label || modelId).replace(' Flash', '');
    setTxt('subnavPresetText', `${shortModel} · ${ratio} · ${renderRes}→${dlRes} · ${cr} cr`);

    // Home right card summary elements
    setTxt('homeCreditPill', dlCr > 0 ? `${cr} cr / video (${renderCr}+${dlCr})` : `${cr} cr / video`);
    setTxt('homeModelName', preset?.label || modelId);
    setTxt('homeSpecSource', srcMode);
    setTxt('homeSpecRatio', ratioLabel);
    setTxt('homeSpecRender', `Render ${renderRes} (${renderCr} cr)`);
    setTxt('homeSpecDur', `${dur} Dtk`);
    setTxt('homeSpecOut', `x${outCnt}`);
    document.getElementById('homeSpecDlRow')?.classList.toggle('upscale', isUpscale);
    setTxt('homeSpecDlText', dlLabel);

    const pTag = document.getElementById('homePromptModeTag');
    if (pTag) {
      pTag.textContent = promptMode === 'gemini' ? 'Auto AI (Gemini)' : 'Manual';
      pTag.classList.toggle('ai', promptMode === 'gemini');
    }
    if (promptMode === 'gemini') {
      setTxt(
        'homePromptPreview',
        hasGemKey
          ? `Gemini ${modelTxt} (${langTxt} · ${styleTxt}) akan membuat prompt otomatis dari gambar produk di tiap kartu.`
          : 'Mode Auto AI aktif, namun Gemini API Key belum diisi. Klik Settings untuk menambahkan API Key.'
      );
    } else {
      const mpText = (s.masterPrompt || '').trim();
      setTxt(
        'homePromptPreview',
        mpText || 'Belum ada prompt utama. Klik Atur untuk menulis prompt atau aktifkan Gemini AI.'
      );
    }
  }

  async function patchSettings(patch) {
    const merged = { ...state.settings, ...patch };
    state.settings = await App().UpdateSettings(merged);
    syncControlsFromSettings();
    renderHomeHub();
    patchCardsInPlace();
    updateBatchBar();
  }

  // --- VIEW 1: HOME HUB ---
  function renderHomeHub() {
    const accounts = state.accounts || [];
    const costEach = Number(state.settings.defaultCreditsCost) || 10;
    const loggedIn = accounts.filter((a) => a.status === 'logged_in').length;
    const totalCredits = accounts.reduce(
      (sum, a) => sum + (a.creditsSynced ? Number(a.credits || 0) : 0),
      0
    );
    const estVideos = accounts.reduce((sum, a) => {
      if (!a.creditsSynced) return sum;
      const accCost = state.settings.defaultModel === 'omniflash-1.2' && state.settings.defaultDownloadUpscale && a.planTier === 'free'
        ? 30
        : costEach;
      return sum + Math.floor(Number(a.credits || 0) / accCost);
    }, 0);

    const setTxt = (id, v) => {
      const el = document.getElementById(id);
      if (el) el.textContent = v;
    };

    setTxt('navAccCount', String(accounts.length));
    setTxt(
      'welcomeAccSummary',
      `${loggedIn}/${accounts.length} akun aktif · ${totalCredits.toLocaleString('id-ID')} kredit · est. ${estVideos} video siap`
    );
    setTxt('homeAccActive', `${loggedIn}/${accounts.length}`);
    setTxt('homeAccCredits', totalCredits.toLocaleString('id-ID'));
    setTxt('homeAccReadyVideos', String(estVideos));
    setTxt('btnGoAllAccounts', accounts.length > 0 ? `Kelola Semua Akun (${accounts.length})` : 'Buka Halaman Akun');

    const prev = document.getElementById('homeAccountsPreview');
    if (!prev) return;

    if (accounts.length === 0) {
      prev.innerHTML = `<div class="acc-empty"><div>Belum ada akun Google Flow. Klik "+ Akun" untuk menambahkan.</div></div>`;
      return;
    }

    const workers = state.queue?.accountWorkers || {};
    const maxPreview = 5;
    const shown = accounts.slice(0, maxPreview);
    const remaining = accounts.length - shown.length;

    prev.innerHTML =
      shown
        .map((acc) => {
          const title = acc.email || acc.name;
          const cr = acc.creditsSynced ? `${Number(acc.credits || 0).toLocaleString('id-ID')} cr` : '—';
          const slot = workers[acc.id] || 0;
          const tierBadge =
            acc.planTier === 'pro'
              ? '<span class="tier-tag pro">PRO</span>'
              : acc.planTier === 'free'
              ? '<span class="tier-tag free">NON-PRO</span>'
              : '';
          return `
            <div class="home-acc-row" data-home-acc="${acc.id}" title="Klik untuk kelola akun ini">
              <div class="home-acc-row-left">
                <span class="status-dot ${escapeHtml(acc.status || 'idle')}"></span>
                <span class="home-acc-email">${escapeHtml(title)}</span>
                ${tierBadge}
              </div>
              <span class="home-acc-cr">${slot ? `Kartu #${slot}` : cr}</span>
            </div>
          `;
        })
        .join('') +
      (remaining > 0 ? `<div class="home-acc-more">+ ${remaining} akun lainnya</div>` : '');
  }

  // --- VIEW 2: ALL ACCOUNTS PAGE ---
  function renderAccountsPage() {
    const grid = document.getElementById('accountsGrid');
    const meta = document.getElementById('accPageMeta');
    const accounts = state.accounts || [];
    const costEach = Number(state.settings.defaultCreditsCost) || 10;
    const workers = state.queue?.accountWorkers || {};

    const loggedIn = accounts.filter((a) => a.status === 'logged_in').length;
    const totalCredits = accounts.reduce(
      (sum, a) => sum + (a.creditsSynced ? Number(a.credits || 0) : 0),
      0
    );
    if (meta) {
      meta.textContent = `${loggedIn}/${accounts.length} aktif · ${totalCredits.toLocaleString('id-ID')} total kredit`;
    }

    if (!grid) return;

    const q = accSearchQuery.trim().toLowerCase();
    const filtered = q
      ? accounts.filter((a) => `${a.email || ''} ${a.name || ''}`.toLowerCase().includes(q))
      : accounts;

    if (filtered.length === 0) {
      grid.innerHTML = `
        <div class="acc-empty" style="grid-column: 1 / -1;">
          <div>${q ? `Tidak ada akun yang cocok dengan "${escapeHtml(accSearchQuery)}".` : 'Belum ada akun Google Flow.'}</div>
          ${!q ? `<button type="button" class="btn btn-primary btn-sm" id="btnEmptyAddAcc">+ Tambah Akun</button>` : ''}
        </div>
      `;
      return;
    }

    grid.innerHTML = filtered
      .map((acc) => {
        const isActive = acc.id === state.activeAccountId;
        const isLoggedIn = acc.status === 'logged_in';
        const isLoggingIn = acc.status === 'logging_in';
        const activeSlot = workers[acc.id] || 0;
        const activeCard = activeSlot ? state.cards.find((c) => c.slot === activeSlot) : null;
        const displayTitle = acc.email || acc.name;
        const hasCredits = Boolean(acc.creditsSynced);
        const creditNum = Number(acc.credits || 0);
        const accCost = state.settings.defaultModel === 'omniflash-1.2' && state.settings.defaultDownloadUpscale && acc.planTier === 'free'
          ? 30
          : costEach;
        const creditClass = !hasCredits ? '' : creditNum < accCost ? 'empty' : creditNum < accCost * 3 ? 'low' : '';
        const creditDisplay = hasCredits ? creditNum.toLocaleString('id-ID') : '—';
        const resetLine = acc.creditResetInfo
          ? escapeHtml(acc.creditResetInfo)
          : hasCredits
          ? 'Aktif'
          : 'Belum sync';
        const tierBadge =
          acc.planTier === 'pro'
            ? '<span class="tier-tag pro" title="Akun Pro: hemat 10 cr (360p → 720p upscale)">PRO</span>'
            : acc.planTier === 'free'
            ? '<span class="tier-tag free" title="Akun Non-Pro: otomatis pakai Omni 1.2 720p Native (30 cr)">NON-PRO</span>'
            : '';
        const modeBadge =
          acc.uiMode === 'mode_a'
            ? '<span class="tier-tag pro" title="Mode A (Composer Langsung): stabil & diprioritaskan otomatis">MODE A</span>'
            : acc.uiMode === 'mode_b'
            ? '<span class="tier-tag free" title="Mode B (Panel Agen): dipakai sebagai cadangan jika Mode A penuh/habis">AGEN</span>'
            : '';

        return `
          <div class="acc-card ${isActive ? 'active' : ''} ${activeSlot ? 'working' : ''}">
            <div class="acc-row-top">
              <div class="acc-ident">
                <span class="status-dot ${escapeHtml(acc.status || 'idle')}"></span>
                <span class="acc-email" title="${escapeHtml(displayTitle)}">${escapeHtml(displayTitle)}</span>
                ${tierBadge}${modeBadge}
              </div>
              <div class="acc-icon-btns">
                <button type="button" class="icon-mini" data-acc-act="edit" data-id="${acc.id}">Edit</button>
                <button type="button" class="icon-mini danger" data-acc-act="delete" data-id="${acc.id}" title="Hapus akun">×</button>
              </div>
            </div>

            <div class="acc-row-credits">
              <div class="acc-credit-val ${creditClass}">
                ${creditDisplay}<span class="acc-credit-unit">kredit</span>
              </div>
              <div class="acc-reset" title="${resetLine}">${resetLine}</div>
            </div>

            ${
              activeSlot
                ? `<div class="acc-worker-tag">
                    <span>Rendering Kartu #${activeSlot}</span>
                    <span>${activeCard?.progress || 0}%</span>
                  </div>`
                : ''
            }

            <div class="acc-row-actions">
              ${
                !isLoggedIn
                  ? `<button type="button" class="btn btn-primary btn-xs" data-acc-act="login" data-id="${acc.id}" ${isLoggingIn ? 'disabled' : ''}>${isLoggingIn ? 'Menunggu...' : 'Login Flow'}</button>`
                  : `<button type="button" class="btn btn-ghost btn-xs" data-acc-act="manual-use" data-id="${acc.id}">Render Manual</button>`
              }
              <button type="button" class="btn btn-ghost btn-xs" data-acc-act="sync" data-id="${acc.id}">Sync</button>
              <button type="button" class="btn btn-ghost btn-xs" data-acc-act="clean" data-id="${acc.id}" title="Bersihkan cache &amp; cookie Flow akun ini (tanpa logout Google)">Bersihkan</button>
              ${isLoggedIn ? `<button type="button" class="btn btn-ghost btn-xs" data-acc-act="login" data-id="${acc.id}">Flow</button>` : ''}
            </div>
          </div>
        `;
      })
      .join('');
  }

  // --- VIEW 3: STUDIO 5 CARDS ---
  function cardAccountOptionsHtml(selectedId) {
    const accounts = state.accounts || [];
    const opts = [
      `<option value="auto" ${!selectedId || selectedId === 'auto' ? 'selected' : ''}>Auto-Switch Kredit</option>`
    ];
    for (const acc of accounts) {
      const label = acc.email || acc.name;
      const tierTxt = acc.planTier === 'pro' ? ' [PRO]' : acc.planTier === 'free' ? ' [Non-Pro]' : '';
      const crTxt = acc.creditsSynced ? ` (${acc.credits} cr)` : '';
      opts.push(
        `<option value="${escapeHtml(acc.id)}" ${selectedId === acc.id ? 'selected' : ''}>${escapeHtml(label + tierTxt + crTxt)}</option>`
      );
    }
    return opts.join('');
  }

  function renderCardsGridInitial() {
    const grid = document.getElementById('cardsGrid');
    if (!grid) return;
    grid.innerHTML = (state.cards || [])
      .map(
        (card) => `
      <article class="scene-card" data-slot="${card.slot}">
        <div class="card-head">
          <span class="card-slot">Kartu ${card.slot}</span>
          <span class="card-status" data-role="status">Kosong</span>
        </div>

        <div class="card-acc-row" data-role="acc-row"></div>

        <div class="drop-zone" data-role="drop-zone" data-slot="${card.slot}" tabindex="0">
          <input type="file" accept="image/*" class="hidden" data-role="file-input" data-slot="${card.slot}" />
        </div>

        <input type="text" class="card-product-input" data-role="card-product" data-slot="${card.slot}" placeholder="Nama produk (kosong = nama asli Flow)" />

        <div class="card-prompt-wrap">
          <div class="card-prompt-head">
            <span class="card-prompt-label" data-role="prompt-label">Ditarik dari Prompt Utama</span>
            <button type="button" class="btn-ai-mini" data-card-act="ai-prompt" data-slot="${card.slot}" title="Buat prompt dari gambar kartu ini via Gemini AI">AI</button>
          </div>
          <textarea rows="2" data-role="card-prompt" data-slot="${card.slot}" placeholder="Prompt otomatis dari pengaturan..."></textarea>
        </div>

        <div class="progress-wrap hidden" data-role="progress-wrap">
          <div class="progress-bar"><div class="progress-fill" data-role="progress-fill"></div></div>
          <div class="progress-msg" data-role="progress-msg"></div>
        </div>

        <div class="video-wrap hidden" data-role="video-wrap">
          <video data-role="video-el" controls muted playsinline></video>
        </div>

        <div class="card-actions" data-role="actions"></div>
      </article>
    `
      )
      .join('');
  }

  function patchCardsInPlace() {
    const grid = document.getElementById('cardsGrid');
    if (!grid) return;
    if (!grid.children.length) renderCardsGridInitial();

    const masterText = state.settings.masterPrompt || '';
    const isManual = studioSubTab === 'manual' || state.settings.renderMode === 'manual';

    for (const card of state.cards || []) {
      const el = grid.querySelector(`.scene-card[data-slot="${card.slot}"]`);
      if (!el) continue;

      el.className = `scene-card st-${card.status}${focusedSlot === card.slot ? ' focused-paste' : ''}`;

      const stEl = el.querySelector('[data-role="status"]');
      const stLabel =
        card.status === 'running'
          ? `${card.progress || 0}%`
          : card.status === 'queued'
          ? 'Antre'
          : card.status === 'completed'
          ? card.downloaded
            ? 'Saved'
            : 'Selesai'
          : card.status === 'error'
          ? 'Error'
          : card.imageUrl
          ? 'Siap'
          : 'Kosong';
      stEl.className = `card-status ${card.status}`;
      stEl.textContent = stLabel;

      const accRow = el.querySelector('[data-role="acc-row"]');
      const isBusy = card.status === 'running' || card.status === 'queued';
      if (isManual) {
        const existingSel = accRow.querySelector('select[data-role="card-account"]');
        const optionsHtml = cardAccountOptionsHtml(card.accountId || 'auto');
        if (!existingSel) {
          accRow.innerHTML = `<select class="card-acc-select" data-role="card-account" data-slot="${card.slot}" ${isBusy ? 'disabled' : ''}>${optionsHtml}</select>`;
        } else {
          if (document.activeElement !== existingSel && existingSel.innerHTML !== optionsHtml) {
            existingSel.innerHTML = optionsHtml;
          }
          existingSel.disabled = isBusy;
        }
      } else {
        const autoLabel =
          (card.status === 'running' || card.status === 'completed') && card.usedAccountName
            ? card.usedAccountName
            : 'Auto-Switch Kredit';
        accRow.innerHTML = `<div class="card-acc-auto" title="${escapeHtml(autoLabel)}">${escapeHtml(autoLabel)}</div>`;
      }

      const dz = el.querySelector('[data-role="drop-zone"]');
      const curImg = dz.querySelector('img')?.getAttribute('src') || '';
      if (curImg !== (card.imageUrl || '') || (!card.imageUrl && !dz.querySelector('.drop-hint'))) {
        dz.classList.toggle('has-img', Boolean(card.imageUrl));
        const fileInput = dz.querySelector('[data-role="file-input"]');
        dz.innerHTML = card.imageUrl
          ? `<img src="${escapeHtml(card.imageUrl)}" alt="Kartu ${card.slot}" />
             <button type="button" class="img-clear" data-card-act="remove-img" data-slot="${card.slot}" title="Hapus gambar">×</button>`
          : `<div class="drop-hint"><strong>Paste (Ctrl+V)</strong>klik atau drop gambar</div>`;
        dz.appendChild(fileInput);
      }

      const prodInp = el.querySelector('[data-role="card-product"]');
      if (prodInp && document.activeElement !== prodInp && !pendingProductSlots.has(card.slot)) {
        const nextProd = card.productName || '';
        // Never wipe a user-filled product name (even before image is uploaded!); only clear via explicit X / Trash buttons!
        if (nextProd !== '') {
          prodInp.value = nextProd;
        }
      }

      const isOverridden = Boolean(card.promptOverride && card.promptOverride.trim());
      const pLbl = el.querySelector('[data-role="prompt-label"]');
      pLbl.textContent = isOverridden
        ? state.settings.promptMode === 'gemini'
          ? 'Prompt AI / khusus'
          : 'Prompt khusus'
        : state.settings.promptMode === 'gemini'
        ? 'Otomatis Gemini AI'
        : 'Dari Prompt Utama';
      const aiBtn = el.querySelector('[data-card-act="ai-prompt"]');
      if (aiBtn) aiBtn.disabled = isBusy || !card.imagePath;

      const ta = el.querySelector('[data-role="card-prompt"]');
      if (document.activeElement !== ta && !pendingPromptSlots.has(card.slot)) {
        const liveProd = (prodInp && prodInp.value.trim()) || card.productName || '';
        const effectivePrompt =
          liveProd && (!isOverridden || pendingProductSlots.has(card.slot))
            ? injectProductIntoPrompt(isOverridden ? card.promptOverride : masterText, liveProd)
            : card.prompt || injectProductIntoPrompt(isOverridden ? card.promptOverride : masterText, liveProd);
        ta.placeholder =
          state.settings.promptMode === 'gemini'
            ? 'Klik AI atau Generate All untuk auto-prompt...'
            : masterText || 'Atur prompt di sub-tab Prompt & Default Flow...';
        ta.value = effectivePrompt;
      }

      const pWrap = el.querySelector('[data-role="progress-wrap"]');
      pWrap.classList.toggle('hidden', !(isBusy || card.status === 'error'));
      el.querySelector('[data-role="progress-fill"]').style.width = `${card.progress || 0}%`;
      const pMsg = el.querySelector('[data-role="progress-msg"]');
      pMsg.className = `progress-msg ${card.status === 'error' ? 'err' : ''}`;
      pMsg.textContent = card.statusMessage || '';

      const isDone = card.status === 'completed' && Boolean(card.videoFileName);
      const vWrap = el.querySelector('[data-role="video-wrap"]');
      const vEl = el.querySelector('[data-role="video-el"]');
      vWrap.classList.toggle('hidden', !(isDone && card.videoUrl));
      if (isDone && card.videoUrl && vEl.getAttribute('src') !== card.videoUrl) {
        vEl.setAttribute('src', card.videoUrl);
      }

      el.querySelector('[data-role="actions"]').innerHTML = `
        ${
          isBusy
            ? `<button type="button" class="btn btn-danger" data-card-act="cancel" data-slot="${card.slot}">Batal</button>`
            : `<button type="button" class="btn btn-primary" data-card-act="generate" data-slot="${card.slot}" ${card.imagePath ? '' : 'disabled title="Upload gambar dulu di kartu ini"'}>Generate</button>`
        }
        <button type="button" class="btn btn-ghost" data-card-act="preview" data-slot="${card.slot}" ${isDone && card.videoUrl ? '' : 'disabled'}>Preview</button>
        <button type="button" class="btn ${card.downloaded ? 'btn-success' : 'btn-ghost'}" data-card-act="download" data-slot="${card.slot}" ${isDone ? '' : 'disabled'}>
          ${card.downloaded ? 'Saved' : 'Unduh'}
        </button>
        <button type="button" class="btn btn-ghost btn-icon" data-card-act="open-folder" data-slot="${card.slot}" title="Buka folder video kartu ini">
          <svg width="13" height="13" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true"><path d="M22 19a2 2 0 0 1-2 2H4a2 2 0 0 1-2-2V5a2 2 0 0 1 2-2h5l2 3h9a2 2 0 0 1 2 2z"/></svg>
        </button>
      `;
    }
  }

  function updateBatchBar() {
    const cards = state.cards || [];
    // ONLY cards with an uploaded image that are NOT yet completed & saved will be run by Generate All!
    const imgCount = cards.filter((c) => Boolean(c.imagePath)).length;
    const savedCount = cards.filter((c) => Boolean(c.imagePath) && c.status === 'completed' && c.downloaded).length;
    const readyCount = cards.filter((c) => Boolean(c.imagePath) && !(c.status === 'completed' && c.downloaded)).length;
    const doneCount = cards.filter((c) => c.status === 'completed' && c.videoFileName).length;
    const costEach = Number(state.settings.defaultCreditsCost) || 10;
    const runningSlots = state.queue?.runningSlots || [];
    const pendingSlots = state.queue?.pendingSlots || [];
    const running = Boolean(state.queue?.isRunning);

    const navLive = document.getElementById('navStudioLive');
    if (navLive) {
      navLive.classList.toggle('hidden', !running);
      navLive.textContent = running ? `${runningSlots.length} aktif` : '';
    }

    const batchInfo = document.getElementById('batchInfo');
    if (batchInfo) {
      if (running) {
        batchInfo.textContent = `${runningSlots.length} jalan · ${pendingSlots.length} antre`;
      } else if (savedCount > 0 && readyCount > 0) {
        batchInfo.textContent = `${readyCount} tersisa (${savedCount} saved) · ${readyCount * costEach} cr`;
      } else if (savedCount > 0 && readyCount === 0) {
        batchInfo.textContent = `${savedCount} semua tersimpan`;
      } else {
        batchInfo.textContent = `${readyCount} siap · ${readyCount * costEach} cr`;
      }
    }

    document.getElementById('btnStopQueue')?.classList.toggle('hidden', !running);
    document.getElementById('btnDownloadAll')?.classList.toggle('hidden', doneCount === 0);

    const clearAllBtn = document.getElementById('btnClearAllImages');
    if (clearAllBtn) {
      const hasAnyData = cards.some(
        (c) => c.status !== 'running' && (c.imagePath || c.videoLocalPath || c.productName || c.promptOverride)
      );
      clearAllBtn.disabled = !hasAnyData;
    }

    const autoPromptBtn = document.getElementById('btnAutoPromptAll');
    if (autoPromptBtn && !autoPromptBtn.dataset.busy) {
      autoPromptBtn.disabled = running || imgCount === 0;
    }

    const genBtn = document.getElementById('btnGenerateAll');
    if (genBtn) {
      genBtn.disabled = running || readyCount === 0;
      if (running) {
        genBtn.textContent = `Jalan (${runningSlots.length})...`;
      } else if (savedCount > 0 && readyCount > 0) {
        genBtn.textContent = `Lanjutkan (${readyCount})`;
      } else {
        genBtn.textContent = 'Generate All';
      }
    }
  }

  // --- LIVE LOG BAR ---
  function renderTerminal() {
    const body = document.getElementById('termBody');
    const latestPrev = document.getElementById('termLatestPreview');
    const badge = document.getElementById('termBadge');
    const dot = document.getElementById('termDot');

    if (body) {
      if (!state.logs || state.logs.length === 0) {
        body.innerHTML = `<div class="term-line term-info"><span class="term-time">[--:--:--]</span><span>Flow Studio siap.</span></div>`;
      } else {
        const ordered = [...state.logs].reverse();
        body.innerHTML = ordered
          .map(
            (l) =>
              `<div class="term-line term-${escapeHtml(l.level || 'info')}"><span class="term-time">[${escapeHtml(
                l.time
              )}]</span><span>${escapeHtml(l.message)}</span></div>`
          )
          .join('');
        body.scrollTop = body.scrollHeight;
      }
    }

    const latest = state.logs[0];
    if (latestPrev) {
      latestPrev.textContent = latest ? `[${latest.time}] ${latest.message}` : 'Flow Studio siap.';
    }

    const runningSlots = state.queue?.runningSlots || [];
    if (state.queue?.isRunning && runningSlots.length > 0) {
      if (dot) dot.classList.add('active');
      if (badge) {
        badge.textContent =
          runningSlots.length > 1
            ? `${runningSlots.length} paralel: #${runningSlots.join(', #')}`
            : `Kartu #${runningSlots[0]}`;
      }
    } else {
      if (dot) dot.classList.remove('active');
      if (badge) {
        if (latest?.level === 'error') badge.textContent = 'Error';
        else if (latest?.level === 'success') badge.textContent = 'Selesai';
        else badge.textContent = 'Standby';
      }
    }
  }

  // --- IMAGE UPLOAD & AUTO-PROMPT / AUTO PRODUCT NAME ---
  async function maybeAutoGenerateCardPrompt(slot) {
    const s = state.settings || {};
    if (!s.geminiApiKey || !s.geminiApiKey.trim()) return;

    if (s.promptMode === 'gemini' && s.geminiAutoOnUpload) {
      if (typeof App().GenerateCardPromptAI !== 'function') return;
      try {
        const updated = await App().GenerateCardPromptAI(Number(slot));
        const idx = state.cards.findIndex((c) => c.slot === Number(slot));
        if (idx !== -1 && updated) state.cards[idx] = mergeIncomingCard(updated);
        patchCardsInPlace();
        updateBatchBar();
      } catch (err) {
        toast(`Auto-prompt Kartu ${slot}: ${errMsg(err)}`, 'error');
      }
      return;
    }

    // In Manual prompt mode: if the uploaded/pasted image has no productName yet,
    // auto-identify the product name via Gemini Vision so prompt & filename get the exact product name!
    const cur = state.cards.find((c) => c.slot === Number(slot));
    const domProd = getDomProductInput(slot)?.value?.trim() || '';
    if (cur && cur.imagePath && !(cur.productName || '').trim() && !domProd && typeof App().IdentifyCardProductName === 'function') {
      try {
        const updated = await App().IdentifyCardProductName(Number(slot));
        const idx = state.cards.findIndex((c) => c.slot === Number(slot));
        if (idx !== -1 && updated) state.cards[idx] = mergeIncomingCard(updated);
        patchCardsInPlace();
      } catch {
        // Silent fallback: queue worker will still try or fall back cleanly
      }
    }
  }

  async function uploadImageToCard(slot, file, skipAutoPrompt = false) {
    // Save any typed/pasted product name on this card BEFORE uploading the image so Go keeps it!
    await flushProductSave(slot);
    const b64 = await fileToBase64(file);
    const card = await App().UploadCardImage(Number(slot), file.name || `paste_${Date.now()}.png`, b64);
    const idx = state.cards.findIndex((c) => c.slot === Number(slot));
    if (idx !== -1) state.cards[idx] = mergeIncomingCard(card);
    patchCardsInPlace();
    updateBatchBar();
    // Ordered workflow: Produk 1 -> Gambar 1 -> Produk 2 -> Gambar 2 -> ...
    // Once image is placed in this card, automatically jump focus to the NEXT empty card's product name box!
    if (!skipAutoPrompt) {
      const nextSlot = findNextEmptyCardSlot(slot);
      if (nextSlot) {
        focusCardProductInput(nextSlot);
      } else {
        setFocusedCardVisual(slot);
      }
      void maybeAutoGenerateCardPrompt(slot);
    }
  }

  async function uploadMultipleImages(files) {
    const imgs = Array.from(files || []).filter((f) => f.type && f.type.startsWith('image/'));
    if (imgs.length === 0) return;

    let slots = state.cards.filter((c) => !c.imageUrl && c.status !== 'running').map((c) => c.slot);
    if (slots.length === 0) {
      slots = state.cards.filter((c) => c.status !== 'running').map((c) => c.slot);
    }

    const loadedSlots = [];
    for (let i = 0; i < imgs.length && i < slots.length; i++) {
      await uploadImageToCard(slots[i], imgs[i], true);
      loadedSlots.push(slots[i]);
    }
    if (loadedSlots.length > 0) {
      toast(`${loadedSlots.length} gambar dimuat ke kartu render.`, 'success');
      const s = state.settings || {};
      if ((s.geminiApiKey || '').trim()) {
        if (s.promptMode === 'gemini' && s.geminiAutoOnUpload) {
          toast(`Membuat prompt AI untuk ${loadedSlots.length} kartu...`);
        }
        for (const sl of loadedSlots) {
          await maybeAutoGenerateCardPrompt(sl);
        }
      }
    }
  }

  // --- SYNC ALL HELPER ---
  async function runSyncAll(triggerBtn) {
    const orig = triggerBtn ? triggerBtn.textContent : '';
    if (triggerBtn) {
      triggerBtn.disabled = true;
      triggerBtn.textContent = 'Syncing...';
    }
    toast('Membaca kredit & tanggal reset semua akun...');
    try {
      const count = await App().SyncAllAccounts();
      toast(`Sync selesai (${count} akun diperbarui).`, 'success');
    } catch (err) {
      toast(errMsg(err), 'error');
    } finally {
      if (triggerBtn) {
        triggerBtn.disabled = false;
        triggerBtn.textContent = orig;
      }
    }
  }

  // --- MODALS ---
  function openAccountModal(editAcc = null) {
    document.getElementById('accountModalTitle').textContent = editAcc
      ? 'Edit Akun Google Flow'
      : 'Tambah Akun Google Flow';
    document.getElementById('accEditId').value = editAcc ? editAcc.id : '';
    document.getElementById('accName').value = editAcc
      ? editAcc.email || editAcc.name
      : `Akun Flow ${state.accounts.length + 1}`;
    document.getElementById('accCredits').value =
      editAcc && editAcc.creditsSynced ? String(editAcc.credits) : '';
    document.getElementById('accResetInfo').value = editAcc ? editAcc.creditResetInfo || '' : '';
    const tierSel = document.getElementById('accPlanTier');
    if (tierSel) tierSel.value = editAcc ? editAcc.planTier || '' : '';
    document.getElementById('accountModal').classList.remove('hidden');
    document.getElementById('accName').focus();
  }

  function openPreviewModal(slot) {
    const card = (state.cards || []).find((c) => c.slot === Number(slot));
    if (!card || !card.videoUrl) {
      toast('Video belum tersedia untuk dipreview.', 'info');
      return;
    }
    previewSlot = card.slot;
    document.getElementById('previewTitle').textContent = `Preview Kartu ${card.slot}`;
    document.getElementById('previewFileName').textContent = card.videoFileName || '';
    const v = document.getElementById('previewVideoEl');
    v.src = card.videoUrl;
    v.currentTime = 0;
    document.getElementById('previewModal').classList.remove('hidden');
    v.play().catch(() => {});
  }

  function openSettingsModal() {
    document.getElementById('setDownloadDir').value = state.settings.downloadDir || '';
    document.getElementById('setHeadless').checked = Boolean(state.settings.headlessGenerate);
    document.getElementById('setAutoRotate').checked = Boolean(state.settings.autoRotateAccount);
    document.getElementById('setChromePath').value = state.settings.chromePath || '';
    document.getElementById('setDelaySec').value = String(state.settings.delayBetweenCardsSec ?? 2);
    document.getElementById('detectedChromeHint').textContent = state.detectedChrome
      ? `Terdeteksi: ${state.detectedChrome}`
      : 'Chrome/Edge tidak terdeteksi otomatis';

    const gk = document.getElementById('setGeminiKey');
    if (gk) {
      gk.value = state.settings.geminiApiKey || '';
      gk.type = 'password';
    }
    const togBtn = document.getElementById('btnToggleGeminiKey');
    if (togBtn) togBtn.textContent = 'Lihat';
    const gm = document.getElementById('setGeminiModel');
    if (gm) {
      const targetModel = state.settings.geminiModel || 'gemini-3.5-flash-lite';
      if (!Array.from(gm.options).some((o) => o.value === targetModel)) {
        const opt = document.createElement('option');
        opt.value = targetModel;
        opt.textContent = targetModel;
        gm.appendChild(opt);
      }
      gm.value = targetModel;
    }
    const gl = document.getElementById('setGeminiLang');
    if (gl) gl.value = state.settings.geminiLanguage || 'en';
    const gs = document.getElementById('setGeminiStyle');
    if (gs) gs.value = state.settings.geminiStyle || 'ugc';
    const ga = document.getElementById('setGeminiAutoUpload');
    if (ga) ga.checked = state.settings.geminiAutoOnUpload !== false;
    const gc = document.getElementById('setGeminiCustomPrompt');
    if (gc) gc.value = state.settings.geminiCustomPrompt || '';
    const gHint = document.getElementById('geminiTestHint');
    if (gHint) gHint.textContent = '';

    document.getElementById('setFlowConfig').value = JSON.stringify(state.flowConfig || {}, null, 2);
    document.getElementById('settingsModal').classList.remove('hidden');
  }

  function closeModal(id) {
    const el = document.getElementById(id);
    if (!el) return;
    el.classList.add('hidden');
    if (id === 'previewModal') {
      const v = document.getElementById('previewVideoEl');
      v.pause();
      v.removeAttribute('src');
    }
  }

  // --- EVENTS ---
  function bindEvents() {
    // Primary top nav
    document.querySelectorAll('[data-nav]').forEach((btn) => {
      btn.addEventListener('click', () => setNav(btn.dataset.nav));
    });

    // Studio sub-tabs
    document.querySelectorAll('[data-subtab]').forEach((btn) => {
      btn.addEventListener('click', () => openStudioTab(btn.dataset.subtab, true));
    });
    document.getElementById('btnSubnavPreset')?.addEventListener('click', () => openStudioTab('setup', false));
    document.getElementById('btnBackToCards')?.addEventListener('click', () => {
      const target = state.settings.renderMode === 'manual' ? 'manual' : 'auto';
      openStudioTab(target, false);
    });

    // Welcome Home buttons
    document.getElementById('btnWelcomeDashboard')?.addEventListener('click', () => setNav('dashboard'));
    document.getElementById('btnWelcomeStudio')?.addEventListener('click', () => {
      const target = state.settings.renderMode === 'manual' ? 'manual' : 'auto';
      openStudioTab(target, false);
    });
    document.getElementById('btnWelcomeAccounts')?.addEventListener('click', () => setNav('accounts'));

    // Donation card & modal on Welcome Home
    const DONATE_URL = '';
    document.getElementById('btnOpenDonate')?.addEventListener('click', () => {
      const hint = document.getElementById('donateLinkHint');
      const openBtn = document.getElementById('btnDonateOpenUrl');
      if (DONATE_URL) {
        if (hint) hint.textContent = DONATE_URL;
        openBtn?.classList.remove('hidden');
      } else {
        openBtn?.classList.add('hidden');
      }
      document.getElementById('donateModal')?.classList.remove('hidden');
    });
    document.getElementById('btnDonateOpenUrl')?.addEventListener('click', () => {
      if (!DONATE_URL) return;
      if (window.runtime && typeof window.runtime.BrowserOpenURL === 'function') {
        window.runtime.BrowserOpenURL(DONATE_URL);
      } else {
        window.open(DONATE_URL, '_blank', 'noopener');
      }
    });

    // Dashboard 2-card hub actions
    document.getElementById('btnHomeSyncAll')?.addEventListener('click', (e) => runSyncAll(e.currentTarget));
    document.getElementById('btnHomeAddAcc')?.addEventListener('click', () => openAccountModal());
    document.getElementById('btnGoAllAccounts')?.addEventListener('click', () => setNav('accounts'));
    document.getElementById('homeAccountsPreview')?.addEventListener('click', () => setNav('accounts'));
    document.getElementById('btnHomeEditPrompt')?.addEventListener('click', () => openStudioTab('setup', false));
    document.getElementById('btnHomeEditFlow')?.addEventListener('click', () => openStudioTab('setup', false));
    document.getElementById('btnEnterAutoMode')?.addEventListener('click', () => openStudioTab('auto', true));
    document.getElementById('btnEnterManualMode')?.addEventListener('click', () => openStudioTab('manual', true));

    // Topbar controls
    document.querySelectorAll('[data-mode]').forEach((btn) => {
      btn.addEventListener('click', async () => {
        const mode = btn.dataset.mode;
        await patchSettings({ mode });
        toast(mode === 'demo' ? 'Mode Demo aktif (tanpa kredit).' : 'Mode Live Google Flow aktif.');
      });
    });
    document.getElementById('btnOpenFolder')?.addEventListener('click', () => App().OpenDownloadsFolder());
    document.getElementById('btnSettings')?.addEventListener('click', openSettingsModal);

    // Studio quick toggles
    document.getElementById('toggleShowBrowser')?.addEventListener('change', (e) => {
      patchSettings({ headlessGenerate: !e.target.checked });
    });
    document.getElementById('toggleAutoDownload')?.addEventListener('change', (e) => {
      patchSettings({ autoDownload: e.target.checked });
    });

    // Parallel workers (1x | 2x | 3x | 5x)
    document.querySelectorAll('[data-parallel]').forEach((btn) => {
      btn.addEventListener('click', async () => {
        const maxParallel = Number(btn.dataset.parallel) || 1;
        await patchSettings({ maxParallel });
        toast(
          maxParallel === 1
            ? 'Mode Antre 1x (berurutan).'
            : `Mode Paralel maks ${maxParallel}x antar akun berbeda.`
        );
      });
    });

    // Accounts Page actions & search
    document.getElementById('btnAddAccount')?.addEventListener('click', () => openAccountModal());
    document.getElementById('btnSyncAll')?.addEventListener('click', (e) => runSyncAll(e.currentTarget));
    document.getElementById('btnCleanAllCache')?.addEventListener('click', async (e) => {
      const btn = e.currentTarget;
      btn.disabled = true;
      btn.textContent = 'Membersihkan...';
      try {
        const res = await App().CleanAllAccountsCache(false);
        toast(res?.message || 'Cache semua akun dibersihkan.', 'success');
      } catch (err) {
        toast(errMsg(err), 'error');
      } finally {
        btn.disabled = false;
        btn.textContent = 'Bersihkan Cache';
      }
    });
    document.getElementById('accSearchInput')?.addEventListener('input', (e) => {
      accSearchQuery = e.target.value || '';
      renderAccountsPage();
    });

    document.getElementById('accountsGrid')?.addEventListener('click', async (e) => {
      if (e.target.closest('#btnEmptyAddAcc')) {
        openAccountModal();
        return;
      }
      const actBtn = e.target.closest('[data-acc-act]');
      if (!actBtn) return;
      e.stopPropagation();
      const act = actBtn.dataset.accAct;
      const id = actBtn.dataset.id;
      const acc = state.accounts.find((a) => a.id === id);
      if (!acc) return;
      try {
        if (act === 'login') {
          toast(`Membuka Chrome untuk login "${acc.name}"...`);
          await App().LaunchAccount(id);
        } else if (act === 'sync') {
          toast(`Sync kredit "${acc.name}"...`);
          const res = await App().CheckAccount(id);
          toast(res.message, res.loggedIn ? 'success' : 'info');
        } else if (act === 'clean') {
          actBtn.disabled = true;
          actBtn.textContent = '...';
          try {
            const res = await App().CleanAccountBrowserData(id, true);
            toast(res?.message || `Cache & cookie Flow "${acc.name}" dibersihkan.`, 'success');
          } finally {
            actBtn.disabled = false;
            actBtn.textContent = 'Bersihkan';
          }
        } else if (act === 'manual-use') {
          state.activeAccountId = await App().ActivateAccount(id);
          // Assign first empty/idle card to this account and jump into Studio Manual
          const targetCard = state.cards.find((c) => !c.imageUrl && c.status !== 'running') || state.cards[0];
          if (targetCard && typeof App().UpdateCardAccount === 'function') {
            await App().UpdateCardAccount(targetCard.slot, id);
          }
          await openStudioTab('manual', true);
        } else if (act === 'edit') {
          openAccountModal(acc);
        } else if (act === 'delete') {
          if (!confirm(`Hapus akun "${acc.name}"?`)) return;
          state.activeAccountId = await App().DeleteAccount(id);
          renderAccountsPage();
          renderHomeHub();
        }
      } catch (err) {
        toast(errMsg(err), 'error');
      }
    });

    // Account modal form
    document.getElementById('accountForm')?.addEventListener('submit', async (e) => {
      e.preventDefault();
      const editId = document.getElementById('accEditId').value;
      const rawName = document.getElementById('accName').value.trim();
      const rawCredits = document.getElementById('accCredits').value.trim();
      const payload = {
        name: rawName,
        email: rawName.includes('@') ? rawName : '',
        credits: rawCredits === '' ? -1 : Number(rawCredits),
        creditResetInfo: document.getElementById('accResetInfo').value.trim(),
        planTier: document.getElementById('accPlanTier')?.value || '',
        notes: ''
      };
      try {
        if (editId) {
          await App().UpdateAccount(editId, payload);
        } else {
          const res = await App().AddAccount(payload);
          state.activeAccountId = res.activeAccountId;
          toast(`Akun "${res.account.name}" ditambahkan.`, 'success');
        }
        closeModal('accountModal');
      } catch (err) {
        toast(errMsg(err), 'error');
      }
    });

    // Prompt source mode (Manual | Auto AI)
    document.querySelectorAll('[data-prompt-mode]').forEach((btn) => {
      btn.addEventListener('click', async () => {
        const promptMode = btn.dataset.promptMode;
        await patchSettings({ promptMode });
        if (promptMode === 'gemini' && !(state.settings.geminiApiKey || '').trim()) {
          toast('Masukkan Gemini API Key di Settings untuk mengaktifkan Auto Prompt AI.', 'info');
        }
      });
    });
    document.getElementById('btnOpenGeminiSettings')?.addEventListener('click', () => {
      openSettingsModal();
      document.getElementById('setGeminiKey')?.focus();
    });

    // Master prompt toolbar
    const masterPromptEl = document.getElementById('masterPrompt');
    document.getElementById('btnPromptWrite')?.addEventListener('click', () => {
      promptEditing = true;
      promptModeInitialized = true;
      masterPromptEl.value = '';
      updatePromptToolbarUI();
      masterPromptEl.focus();
    });
    document.getElementById('btnPromptEdit')?.addEventListener('click', () => {
      promptEditing = true;
      promptModeInitialized = true;
      updatePromptToolbarUI();
      masterPromptEl.focus();
      masterPromptEl.setSelectionRange(masterPromptEl.value.length, masterPromptEl.value.length);
    });
    document.getElementById('btnPromptSave')?.addEventListener('click', async () => {
      const val = masterPromptEl.value;
      clearTimeout(masterPromptTimer);
      promptEditing = false;
      promptModeInitialized = true;
      state.settings.masterPrompt = val;
      syncMasterPromptPreviewToCards(val);
      updatePromptToolbarUI();
      try {
        await patchSettings({ masterPrompt: val });
        toast('Prompt utama disimpan ke semua 10 kartu.', 'success');
      } catch (err) {
        toast(errMsg(err), 'error');
      }
    });
    masterPromptEl?.addEventListener('input', (e) => {
      const val = e.target.value;
      state.settings.masterPrompt = val;
      syncMasterPromptPreviewToCards(val);
      clearTimeout(masterPromptTimer);
      masterPromptTimer = setTimeout(() => {
        patchSettings({ masterPrompt: val });
      }, 450);
    });

    // Flow Default Preset selector (preserves chosen 9:16 or 16:9 orientation!)
    document.getElementById('selModel')?.addEventListener('change', (e) => {
      const model = e.target.value;
      const preset = getPreset(model);
      const curRatio = state.settings.defaultAspectRatio === '16:9' ? '16:9' : '9:16';
      patchSettings({
        defaultModel: preset ? preset.id : model,
        defaultSourceMode: preset?.flowSourceMode || 'Bahan',
        defaultDuration: preset?.defaultDuration || 10,
        defaultRenderCredits: preset?.renderCredits ?? 10,
        defaultDownloadCredits: preset?.downloadCredits ?? 0,
        defaultCreditsCost: preset?.defaultCredits || 10,
        defaultAspectRatio: curRatio,
        defaultRenderResolution: preset?.renderResolution || '360p',
        defaultResolution: preset?.defaultResolution || '720p',
        defaultDownloadUpscale: Boolean(preset?.downloadUpscale),
        defaultOutputCount: preset?.outputCount || 1
      });
    });

    // Aspect Ratio selector (Portrait 9:16 default | Landscape 16:9)
    document.querySelectorAll('[data-aspect-ratio]').forEach((btn) => {
      btn.addEventListener('click', async () => {
        const ratio = btn.dataset.aspectRatio === '16:9' ? '16:9' : '9:16';
        await patchSettings({ defaultAspectRatio: ratio });
        toast(ratio === '16:9' ? 'Orientasi diset ke Landscape (16:9).' : 'Orientasi diset ke Portrait (9:16).');
      });
    });

    // Local Hybrid Upscale mode selector & 1-click FFmpeg / AI Real-ESRGAN installers
    document.getElementById('selLocalUpscale')?.addEventListener('change', async (e) => {
      const mode = e.target.value || 'off';
      await patchSettings({ localUpscaleMode: mode });
      const labels = {
        off: 'Upscale lokal dimatikan (pakai 720p Flow saja).',
        ffmpeg_720: 'Upscale lokal: 720p HD Cepat (FFmpeg) aktif.',
        ffmpeg_1080: 'Upscale lokal: 1080p Full HD Cepat (FFmpeg) aktif.',
        ai_1080: 'Upscale lokal: 1080p AI Super-Res (Real-ESRGAN + FFmpeg) aktif.'
      };
      toast(labels[mode] || 'Mode upscale diperbarui.');
    });

    document.getElementById('btnInstallFFmpeg')?.addEventListener('click', async (e) => {
      const btn = e.currentTarget;
      btn.disabled = true;
      btn.textContent = 'Mengunduh...';
      toast('Mengunduh FFmpeg portable (~90 MB), pantau progres di Live Terminal...', 'info');
      try {
        const st = await App().InstallFFmpeg();
        state.upscaler = st || state.upscaler;
        renderUpscalerStatus();
        toast('FFmpeg berhasil terpasang! Siap untuk upscale 720p & 1080p.', 'success');
      } catch (err) {
        toast(`Gagal install FFmpeg: ${errMsg(err)}`, 'error');
      } finally {
        btn.disabled = false;
        btn.textContent = 'Install FFmpeg';
      }
    });

    document.getElementById('btnInstallRealESRGAN')?.addEventListener('click', async (e) => {
      const btn = e.currentTarget;
      btn.disabled = true;
      btn.textContent = 'Mengunduh...';
      toast('Mengunduh AI Real-ESRGAN (Vulkan GPU), pantau progres di Live Terminal...', 'info');
      try {
        const st = await App().InstallRealESRGAN();
        state.upscaler = st || state.upscaler;
        renderUpscalerStatus();
        toast('AI Real-ESRGAN berhasil terpasang! Siap untuk 1080p AI Super-Res.', 'success');
      } catch (err) {
        toast(`Gagal install Real-ESRGAN: ${errMsg(err)}`, 'error');
      } finally {
        btn.disabled = false;
        btn.textContent = 'Install AI';
      }
    });

    document.getElementById('btnPreviewUpscale')?.addEventListener('click', async (e) => {
      if (!previewSlot) return;
      const btn = e.currentTarget;
      const mode = state.settings.localUpscaleMode && state.settings.localUpscaleMode !== 'off'
        ? state.settings.localUpscaleMode
        : 'ffmpeg_1080';
      btn.disabled = true;
      btn.textContent = 'Upscaling...';
      toast(`Memproses upscale lokal (${mode}) pada Kartu #${previewSlot}...`, 'info');
      try {
        const updated = await App().UpscaleCardNow(previewSlot, mode);
        if (updated) {
          const idx = (state.cards || []).findIndex((c) => c.slot === previewSlot);
          if (idx !== -1) state.cards[idx] = updated;
          const v = document.getElementById('previewVideoEl');
          if (v && updated.videoUrl) {
            v.src = updated.videoUrl;
            v.currentTime = 0;
            v.play().catch(() => {});
          }
          patchCardsInPlace();
        }
        toast(`Kartu #${previewSlot} berhasil di-upscale lokal!`, 'success');
      } catch (err) {
        toast(`Upscale gagal: ${errMsg(err)}`, 'error');
      } finally {
        btn.disabled = false;
        btn.textContent = 'Upscale 1080p';
      }
    });

    // Bulk upload 1-5 images
    document.getElementById('btnBulkUpload')?.addEventListener('click', async () => {
      try {
        if (typeof App().PickCardImagesBulk === 'function') {
          const prevPaths = new Map((state.cards || []).map((c) => [c.slot, c.imagePath || '']));
          const cards = await App().PickCardImagesBulk();
          if (cards) {
            state.cards = cards;
            patchCardsInPlace();
            updateBatchBar();
            const s = state.settings || {};
            if (s.promptMode === 'gemini' && s.geminiAutoOnUpload && (s.geminiApiKey || '').trim()) {
              const newlyFilled = cards.filter((c) => c.imagePath && c.imagePath !== prevPaths.get(c.slot));
              if (newlyFilled.length > 0) {
                toast(`Membuat prompt AI untuk ${newlyFilled.length} kartu...`);
                for (const c of newlyFilled) {
                  await maybeAutoGenerateCardPrompt(c.slot);
                }
              }
            }
          }
        }
      } catch (err) {
        toast(errMsg(err), 'error');
      }
    });

    // Delete All Pictures button (keeps individual X buttons intact)
    document.getElementById('btnClearAllImages')?.addEventListener('click', async () => {
      try {
        if (typeof App().ClearAllCardImages === 'function') {
          for (const c of state.cards || []) {
            if (c.status !== 'running') clearPendingCardEdit(c.slot, true);
          }
          const cards = await App().ClearAllCardImages();
          if (cards) {
            state.cards = cards;
            patchCardsInPlace();
            updateBatchBar();
            focusFirstEmptyCardProduct();
            toast('Semua gambar pada kartu berhasil dihapus.', 'info');
          }
        }
      } catch (err) {
        toast(errMsg(err), 'error');
      }
    });

    // Auto Prompt AI button right before Generate All
    document.getElementById('btnAutoPromptAll')?.addEventListener('click', async () => {
      const btn = document.getElementById('btnAutoPromptAll');
      if (!(state.settings.geminiApiKey || '').trim()) {
        toast('Gemini API Key belum diisi. Buka Settings untuk mengaturnya.', 'error');
        openSettingsModal();
        document.getElementById('setGeminiKey')?.focus();
        return;
      }
      btn.disabled = true;
      btn.dataset.busy = '1';
      btn.textContent = 'Membuat...';
      try {
        await flushAllPendingCardEdits();
        const cards = await App().GenerateAllPromptsAI();
        if (cards) {
          state.cards = cards.map((c) => mergeIncomingCard(c));
          patchCardsInPlace();
          updateBatchBar();
        }
        toast('Prompt AI berhasil dibuat dari gambar kartu.', 'success');
      } catch (err) {
        toast(errMsg(err), 'error');
      } finally {
        delete btn.dataset.busy;
        btn.textContent = 'Auto Prompt AI';
        updateBatchBar();
      }
    });

    // Queue actions
    document.getElementById('btnGenerateAll')?.addEventListener('click', async () => {
      try {
        await flushAllPendingCardEdits();
        await App().StartQueueAll();
      } catch (err) {
        toast(errMsg(err), 'error');
      }
    });
    document.getElementById('btnStopQueue')?.addEventListener('click', () => App().StopQueue());
    document.getElementById('btnDownloadAll')?.addEventListener('click', async () => {
      const n = await App().DownloadAllCompleted();
      toast(n > 0 ? `${n} video tersimpan.` : 'Belum ada video selesai.', n > 0 ? 'success' : 'info');
    });

    // Preview modal actions
    document.getElementById('btnPreviewFolder')?.addEventListener('click', () => {
      if (previewSlot && typeof App().OpenCardFolder === 'function') {
        App().OpenCardFolder(previewSlot);
      } else {
        App().OpenDownloadsFolder();
      }
    });
    document.getElementById('btnPreviewDownload')?.addEventListener('click', async () => {
      if (!previewSlot) return;
      try {
        const p = await App().DownloadCard(previewSlot);
        toast(`Tersimpan: ${p}`, 'success');
      } catch (err) {
        toast(errMsg(err), 'error');
      }
    });

    // Settings modal
    document.getElementById('btnPickFolder')?.addEventListener('click', async () => {
      const dir = await App().PickDownloadFolder();
      if (dir) document.getElementById('setDownloadDir').value = dir;
    });
    document.getElementById('btnToggleGeminiKey')?.addEventListener('click', () => {
      const inp = document.getElementById('setGeminiKey');
      const btn = document.getElementById('btnToggleGeminiKey');
      if (!inp || !btn) return;
      const showing = inp.type === 'text';
      inp.type = showing ? 'password' : 'text';
      btn.textContent = showing ? 'Lihat' : 'Sembunyikan';
    });
    document.getElementById('btnTestGeminiKey')?.addEventListener('click', async () => {
      const btn = document.getElementById('btnTestGeminiKey');
      const hint = document.getElementById('geminiTestHint');
      const selModel = document.getElementById('setGeminiModel');
      const key = (document.getElementById('setGeminiKey')?.value || '').trim();
      const model = selModel?.value || 'gemini-3.5-flash-lite';
      btn.disabled = true;
      btn.textContent = 'Menguji...';
      if (hint) hint.textContent = 'Menghubungi Gemini API...';
      try {
        const res = await App().TestGeminiKey(key, model);
        if (hint) hint.textContent = res;
        toast(res, 'success');
        // Refresh available models live from this API key
        if (typeof App().ListGeminiModels === 'function' && selModel) {
          const liveModels = await App().ListGeminiModels(key).catch(() => []);
          if (Array.isArray(liveModels) && liveModels.length > 0) {
            const curVal = selModel.value;
            const merged = Array.from(new Set(['gemini-3.5-flash-lite', ...liveModels]));
            selModel.innerHTML = merged
              .map((m) => `<option value="${escapeHtml(m)}">${escapeHtml(m === 'gemini-3.5-flash-lite' ? m + ' (Disarankan)' : m)}</option>`)
              .join('');
            selModel.value = merged.includes(curVal) ? curVal : merged[0];
          }
        }
      } catch (err) {
        if (hint) hint.textContent = errMsg(err);
        toast(errMsg(err), 'error');
      } finally {
        btn.disabled = false;
        btn.textContent = 'Tes Key';
      }
    });
    document.getElementById('btnSaveSettings')?.addEventListener('click', async () => {
      try {
        const parsedFlow = JSON.parse(document.getElementById('setFlowConfig').value);
        await patchSettings({
          downloadDir: document.getElementById('setDownloadDir').value.trim(),
          headlessGenerate: document.getElementById('setHeadless').checked,
          autoRotateAccount: document.getElementById('setAutoRotate').checked,
          chromePath: document.getElementById('setChromePath').value.trim(),
          delayBetweenCardsSec: Number(document.getElementById('setDelaySec').value) || 0,
          geminiApiKey: (document.getElementById('setGeminiKey')?.value || '').trim(),
          geminiModel: document.getElementById('setGeminiModel')?.value || 'gemini-3.5-flash-lite',
          geminiLanguage: document.getElementById('setGeminiLang')?.value || 'en',
          geminiStyle: document.getElementById('setGeminiStyle')?.value || 'ugc',
          geminiAutoOnUpload: Boolean(document.getElementById('setGeminiAutoUpload')?.checked),
          geminiCustomPrompt: (document.getElementById('setGeminiCustomPrompt')?.value || '').trim()
        });
        state.flowConfig = await App().SaveFlowConfig(parsedFlow);
        closeModal('settingsModal');
        toast('Settings disimpan.', 'success');
      } catch (err) {
        toast(`Gagal simpan: ${errMsg(err)}`, 'error');
      }
    });

    // Live Log Bar toggle
    const toggleTerminal = () => {
      const term = document.getElementById('liveTerminal');
      const collapsed = term.classList.toggle('collapsed');
      document.body.classList.toggle('term-collapsed', collapsed);
      document.getElementById('btnTermToggle').textContent = collapsed ? 'Tampilkan' : 'Sembunyikan';
    };
    document.getElementById('btnTermToggle')?.addEventListener('click', (e) => {
      e.stopPropagation();
      toggleTerminal();
    });
    document.getElementById('termHeader')?.addEventListener('click', toggleTerminal);
    document.getElementById('btnTermClear')?.addEventListener('click', (e) => {
      e.stopPropagation();
      state.logs = [];
      renderTerminal();
    });

    // Close modals + Escape
    document.querySelectorAll('[data-close]').forEach((btn) => {
      btn.addEventListener('click', () => closeModal(btn.dataset.close));
    });
    document.addEventListener('keydown', (e) => {
      if (e.key === 'Escape') {
        ['accountModal', 'settingsModal', 'previewModal', 'donateModal'].forEach((id) => {
          const el = document.getElementById(id);
          if (el && !el.classList.contains('hidden')) closeModal(id);
        });
      }
    });

    // 5 Cards delegation
    const grid = document.getElementById('cardsGrid');
    grid.addEventListener('click', async (e) => {
      const cardEl = e.target.closest('.scene-card');
      if (cardEl) {
        focusedSlot = Number(cardEl.dataset.slot);
        document.querySelectorAll('.scene-card').forEach((c) => {
          c.classList.toggle('focused-paste', Number(c.dataset.slot) === focusedSlot);
        });
      }

      const actBtn = e.target.closest('[data-card-act]');
      if (actBtn) {
        e.stopPropagation();
        const act = actBtn.dataset.cardAct;
        const slot = Number(actBtn.dataset.slot);
        try {
          if (act === 'remove-img') {
            clearPendingCardEdit(slot, true);
            await App().RemoveCardImage(slot);
          } else if (act === 'ai-prompt') {
            if (!(state.settings.geminiApiKey || '').trim()) {
              toast('Gemini API Key belum diisi. Buka Settings untuk mengaturnya.', 'error');
              openSettingsModal();
              document.getElementById('setGeminiKey')?.focus();
              return;
            }
            actBtn.disabled = true;
            actBtn.textContent = '...';
            try {
              await flushAllPendingCardEdits();
              const updated = await App().GenerateCardPromptAI(slot);
              const idx = state.cards.findIndex((c) => c.slot === slot);
              if (idx !== -1 && updated) state.cards[idx] = mergeIncomingCard(updated);
              patchCardsInPlace();
              updateBatchBar();
              toast(`Prompt AI Kartu ${slot} berhasil dibuat.`, 'success');
            } finally {
              actBtn.textContent = 'AI';
              actBtn.disabled = false;
            }
          } else if (act === 'generate') {
            await flushAllPendingCardEdits();
            await App().GenerateCard(slot);
          } else if (act === 'cancel') {
            await App().CancelCard(slot);
          } else if (act === 'preview') {
            openPreviewModal(slot);
          } else if (act === 'download') {
            const p = await App().DownloadCard(slot);
            toast(`Tersimpan: ${p}`, 'success');
          } else if (act === 'open-folder') {
            if (typeof App().OpenCardFolder === 'function') {
              await App().OpenCardFolder(slot);
            } else {
              await App().OpenDownloadsFolder();
            }
          }
        } catch (err) {
          toast(errMsg(err), 'error');
        }
        return;
      }

      const dz = e.target.closest('[data-role="drop-zone"]');
      if (dz && !dz.querySelector('img')) {
        dz.querySelector('[data-role="file-input"]').click();
      }
    });

    grid.addEventListener('change', async (e) => {
      if (e.target.matches('[data-role="file-input"]') && e.target.files[0]) {
        await uploadImageToCard(e.target.dataset.slot, e.target.files[0]);
        e.target.value = '';
        return;
      }
      if (e.target.matches('[data-role="card-account"]')) {
        const slot = Number(e.target.dataset.slot);
        const accId = e.target.value;
        try {
          if (typeof App().UpdateCardAccount === 'function') {
            await App().UpdateCardAccount(slot, accId);
          }
        } catch (err) {
          toast(errMsg(err), 'error');
        }
      }
    });

    grid.addEventListener('input', (e) => {
      if (e.target.matches('[data-role="card-product"]')) {
        const slot = Number(e.target.dataset.slot);
        const val = e.target.value;
        productEditSeq.set(slot, (productEditSeq.get(slot) || 0) + 1);
        pendingProductSlots.set(slot, val);
        const card = state.cards.find((c) => c.slot === slot);
        if (card) {
          card.productName = val;
          const base = card.promptOverride && card.promptOverride.trim() ? card.promptOverride : state.settings.masterPrompt || '';
          card.prompt = injectProductIntoPrompt(base, val);
          const ta = grid.querySelector(`.scene-card[data-slot="${slot}"] [data-role="card-prompt"]`);
          if (ta && document.activeElement !== ta) {
            ta.value = card.prompt;
          }
        }
        clearTimeout(overrideTimers.get(`prod-${slot}`));
        overrideTimers.set(
          `prod-${slot}`,
          setTimeout(() => {
            void flushProductSave(slot);
          }, 150)
        );
        return;
      }
      if (!e.target.matches('[data-role="card-prompt"]')) return;
      const slot = Number(e.target.dataset.slot);
      const val = e.target.value;
      const card = state.cards.find((c) => c.slot === slot);
      const masterWithProd = injectProductIntoPrompt(state.settings.masterPrompt || '', card?.productName || '');
      const overrideVal = val.trim() === masterWithProd.trim() ? '' : val;
      promptEditSeq.set(slot, (promptEditSeq.get(slot) || 0) + 1);
      pendingPromptSlots.set(slot, overrideVal);
      if (card) {
        card.promptOverride = overrideVal;
        card.prompt = val;
      }
      clearTimeout(overrideTimers.get(slot));
      overrideTimers.set(
        slot,
        setTimeout(() => {
          void flushPromptSave(slot);
        }, 180)
      );
    });

    // Flush product name / prompt edits immediately when leaving an input box so moving between cards NEVER loses edits
    grid.addEventListener('focusout', (e) => {
      if (e.target.matches('[data-role="card-product"]')) {
        void flushProductSave(Number(e.target.dataset.slot));
      } else if (e.target.matches('[data-role="card-prompt"]')) {
        void flushPromptSave(Number(e.target.dataset.slot));
      }
    });

    // Pressing Enter inside a card's product name box saves it immediately and moves to THIS card's image box (or next card's product box if image already exists)!
    grid.addEventListener('keydown', async (e) => {
      if (e.key === 'Enter' && e.target.matches('[data-role="card-product"]')) {
        e.preventDefault();
        const slot = Number(e.target.dataset.slot);
        await flushProductSave(slot);
        e.target.blur();
        const card = state.cards.find((c) => c.slot === slot);
        if (card && !card.imageUrl) {
          focusCardImageZone(slot);
        } else {
          const nextSlot = findNextEmptyCardSlot(slot);
          if (nextSlot) focusCardProductInput(nextSlot);
        }
      }
    });

    // Drag & drop (single card or multi-image bulk drop)
    grid.addEventListener('dragover', (e) => {
      e.preventDefault();
      const dz = e.target.closest('[data-role="drop-zone"]');
      if (dz) dz.classList.add('dragover');
      else grid.classList.add('bulk-dragover');
    });
    grid.addEventListener('dragleave', (e) => {
      const dz = e.target.closest('[data-role="drop-zone"]');
      if (dz) dz.classList.remove('dragover');
      if (!grid.contains(e.relatedTarget)) grid.classList.remove('bulk-dragover');
    });
    grid.addEventListener('drop', async (e) => {
      e.preventDefault();
      grid.classList.remove('bulk-dragover');
      const dz = e.target.closest('[data-role="drop-zone"]');
      if (dz) dz.classList.remove('dragover');

      const imgFiles = Array.from(e.dataTransfer?.files || []).filter(
        (f) => f.type && f.type.startsWith('image/')
      );
      if (imgFiles.length === 0) return;

      if (imgFiles.length > 1 || !dz) {
        await uploadMultipleImages(imgFiles);
      } else {
        await uploadImageToCard(dz.dataset.slot, imgFiles[0]);
      }
    });

    // Global Smart Paste (Ctrl+V) in Studio Cards view:
    // Ordered workflow:
    // 1) Start in Nama Produk Kartu 1 -> paste product title -> auto-saves & jumps focus to Kotak Gambar Kartu 1!
    // 2) Paste image -> lands in Kartu 1 -> auto-jumps focus to Nama Produk Kartu 2!
    // 3) Paste product title Kartu 2 -> auto-jumps to Kotak Gambar Kartu 2 -> paste image -> Nama Produk Kartu 3 -> ...
    document.addEventListener('paste', async (e) => {
      if (currentNav !== 'studio' || studioSubTab === 'setup') return;
      const items = Array.from(e.clipboardData?.items || []);
      const imgItem = items.find((it) => it.type && it.type.startsWith('image/'));
      const plainText = (e.clipboardData?.getData('text/plain') || '').trim();
      const activeEl = document.activeElement;
      const activeInProduct = Boolean(activeEl && activeEl.matches('[data-role="card-product"]'));

      if (activeEl && (activeEl.tagName === 'INPUT' || activeEl.tagName === 'TEXTAREA' || activeEl.isContentEditable)) {
        // Pasting product title text into Nama Produk box (even Shopee rich titles with badge icons):
        // let the browser paste the text normally, then immediately save & jump to THIS card's image box if no image yet!
        if (activeInProduct && plainText !== '') {
          const curSlot = Number(activeEl.dataset.slot);
          const curCard = state.cards.find((c) => c.slot === curSlot);
          setTimeout(async () => {
            await flushProductSave(curSlot);
            if (curCard && !curCard.imageUrl) {
              focusCardImageZone(curSlot);
            }
          }, 50);
          return;
        }
        // Any other input/textarea or non-image paste -> let normal browser paste run
        if (!activeInProduct || !imgItem) {
          return;
        }
      }
      if (!imgItem) return;

      e.preventDefault();
      const file = imgItem.getAsFile();
      if (!file) return;

      let targetSlot = null;
      if (activeInProduct) {
        const curSlot = Number(activeEl.dataset.slot);
        await flushProductSave(curSlot);
        const curCard = state.cards.find((c) => c.slot === curSlot);
        if (curCard && !curCard.imageUrl) {
          targetSlot = curSlot;
        } else {
          targetSlot = findNextEmptyCardSlot(curSlot) || curSlot;
        }
      } else {
        const focusedCard = focusedSlot ? state.cards.find((c) => c.slot === focusedSlot) : null;
        const activeInDrop = activeEl?.matches('[data-role="drop-zone"]');
        if (activeInDrop && focusedSlot) {
          targetSlot = focusedSlot;
        } else if (focusedCard && !focusedCard.imageUrl) {
          targetSlot = focusedCard.slot;
        } else {
          const nextEmpty = state.cards.find((c) => !c.imageUrl);
          targetSlot = nextEmpty ? nextEmpty.slot : focusedSlot || 1;
        }
      }

      try {
        // uploadImageToCard keeps this card's productName and automatically moves focus to the NEXT card's Nama Produk box!
        await uploadImageToCard(targetSlot, file);
      } catch (err) {
        toast(`Gagal paste gambar: ${errMsg(err)}`, 'error');
      }
    });
  }

  init().catch((err) => {
    console.error(err);
    toast(errMsg(err), 'error');
  });
})();
