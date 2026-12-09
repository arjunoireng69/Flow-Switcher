(() => {
  const ACC_STATUS = {
    logged_in: { label: 'Login Aktif', cls: 'badge-logged_in' },
    logging_in: { label: 'Menunggu Login...', cls: 'badge-logging_in' },
    needs_login: { label: 'Perlu Login', cls: 'badge-needs_login' },
    idle: { label: 'Belum Login', cls: 'badge-idle' }
  };

  let state = {
    accounts: [],
    activeAccountId: '',
    cards: [],
    settings: {},
    queue: { isRunning: false, currentSlot: 0, pendingSlots: [] },
    presets: [],
    flowConfig: {},
    logs: [],
    detectedChrome: ''
  };

  let currentView = 'home'; // 'home' | 'studio'
  let focusedSlot = null;
  let masterPromptTimer = null;
  let promptEditing = false;
  let promptModeInitialized = false;
  const overrideTimers = new Map();

  function updatePromptToolbarUI() {
    const mp = document.getElementById('masterPrompt');
    const badge = document.getElementById('promptStatusBadge');
    const btnEdit = document.getElementById('btnPromptEdit');
    const btnSave = document.getElementById('btnPromptSave');
    if (!mp) return;
    mp.readOnly = !promptEditing;
    if (badge) {
      badge.textContent = promptEditing ? 'Mode Edit' : 'Tersimpan ✓';
      badge.classList.toggle('editing', promptEditing);
    }
    if (btnEdit) btnEdit.disabled = promptEditing;
    if (btnSave) btnSave.disabled = !promptEditing;
  }

  function syncMasterPromptPreviewToCards(val) {
    for (const card of state.cards || []) {
      if (!card.promptOverride || !card.promptOverride.trim()) {
        const ta = document.querySelector(`.scene-card[data-slot="${card.slot}"] [data-role="card-prompt"]`);
        if (ta && document.activeElement !== ta) {
          ta.value = val;
          ta.placeholder = val || 'Isi prompt di kolom atas...';
        }
      }
    }
  }

  function App() {
    return window.go.main.App;
  }

  function errMsg(err) {
    return typeof err === 'string' ? err : err?.message || String(err);
  }

  function escapeHtml(str) {
    return String(str || '')
      .replace(/&/g, '&amp;')
      .replace(/</g, '&lt;')
      .replace(/>/g, '&gt;')
      .replace(/"/g, '&quot;');
  }

  function toast(message, type = 'info') {
    const el = document.createElement('div');
    el.className = `toast ${type}`;
    el.textContent = String(message || '');
    document.getElementById('toastContainer').appendChild(el);
    setTimeout(() => el.remove(), 3600);
  }

  function fileToBase64(file) {
    return new Promise((resolve, reject) => {
      const r = new FileReader();
      r.onload = () => resolve(String(r.result || ''));
      r.onerror = () => reject(new Error('Gagal membaca gambar'));
      r.readAsDataURL(file);
    });
  }

  async function waitForWails() {
    for (let i = 0; i < 60; i++) {
      if (window.go && window.go.main && window.go.main.App && window.runtime) return;
      await new Promise((r) => setTimeout(r, 50));
    }
    throw new Error('Wails runtime tidak terdeteksi.');
  }

  // --- Navigation ---
  function showView(view) {
    currentView = view;
    document.getElementById('viewHome').classList.toggle('hidden', view !== 'home');
    document.getElementById('viewStudio').classList.toggle('hidden', view !== 'studio');
    if (view === 'home') {
      renderHomeAccounts();
    } else {
      renderStudioHeader();
      renderCardsFull();
      updateBatchBar();
    }
  }

  async function openAccountStudio(accountId) {
    if (accountId) {
      state.activeAccountId = await App().ActivateAccount(accountId);
    }
    showView('studio');
  }

  // --- Bootstrap ---
  async function init() {
    await waitForWails();
    state = await App().GetState();
    populateModelDropdown();
    syncControlsFromSettings();
    renderHomeAccounts();
    renderStatusBar();
    bindEvents();
    bindWailsEvents();
  }

  function bindWailsEvents() {
    window.runtime.EventsOn('accounts', (accounts) => {
      state.accounts = accounts || [];
      renderHomeAccounts();
      renderStudioHeader();
    });
    window.runtime.EventsOn('active_account', (accountId) => {
      if (accountId) {
        state.activeAccountId = accountId;
        renderHomeAccounts();
        renderStudioHeader();
      }
    });
    window.runtime.EventsOn('cards', (cards) => {
      state.cards = cards || [];
      if (currentView === 'studio') {
        patchCardsInPlace();
        updateBatchBar();
      }
    });
    window.runtime.EventsOn('settings', (settings) => {
      state.settings = settings || {};
      syncControlsFromSettings();
      if (currentView === 'studio') updateBatchBar();
    });
    window.runtime.EventsOn('queue', (queue) => {
      state.queue = queue || { isRunning: false, currentSlot: 0, pendingSlots: [] };
      if (currentView === 'studio') updateBatchBar();
      if (state.queue.isRunning) {
        setTerminalStatus(`Generating Kartu #${state.queue.currentSlot || '-'}`, true);
      } else {
        setTerminalStatus('Standby', false);
      }
    });
    window.runtime.EventsOn('log', (entry) => {
      if (!entry) return;
      state.logs.unshift(entry);
      if (state.logs.length > 80) state.logs.length = 80;
      renderStatusBar();
      renderLogModalIfOpen();
    });
    window.runtime.EventsOn('login_success', (info) => {
      const cr = info?.credits !== null && info?.credits !== undefined ? ` • ${info.credits} kredit` : '';
      const rst = info?.resetInfo ? ` (${info.resetInfo})` : '';
      toast(`Login "${info?.name || 'Akun'}" berhasil${cr}${rst}! Browser ditutup otomatis.`, 'success');
    });
    window.runtime.EventsOn('auto_download', (info) => {
      if (info) toast(`Kartu ${info.slot} tersimpan otomatis: ${info.fileName}`, 'success');
    });
  }

  // --- Model / Duration / Credit Sync (Mirrors Google Flow) ---
  function getPreset(modelId) {
    return (state.presets || []).find((m) => m.id === modelId) || (state.presets || [])[0];
  }

  function populateModelDropdown() {
    const sel = document.getElementById('selModel');
    sel.innerHTML = (state.presets || [])
      .map((m) => `<option value="${m.id}">${escapeHtml(m.label)}</option>`)
      .join('');
  }

  function populateDurationDropdown(modelId, currentDur) {
    const preset = getPreset(modelId);
    const durs = preset?.durations || [4, 6, 8, 10];
    const sel = document.getElementById('selDuration');
    sel.innerHTML = durs.map((d) => `<option value="${d}">${d} detik</option>`).join('');
    if (durs.includes(Number(currentDur))) {
      sel.value = String(currentDur);
    } else {
      sel.value = String(preset?.defaultDuration || durs[durs.length - 1]);
    }
  }

  function lookupCreditsFor(modelId, duration) {
    const preset = getPreset(modelId);
    if (!preset) return 15;
    if (preset.creditsByDur && preset.creditsByDur[duration] !== undefined) {
      return preset.creditsByDur[duration];
    }
    return preset.defaultCredits || 15;
  }

  function syncControlsFromSettings() {
    const s = state.settings || {};
    document.querySelectorAll('.seg-btn').forEach((b) => {
      b.classList.toggle('active', b.dataset.mode === (s.mode || 'live'));
    });

    const showBrowser = document.getElementById('toggleShowBrowser');
    if (showBrowser) {
      showBrowser.checked = !Boolean(s.headlessGenerate);
      document.getElementById('pillShowBrowser').classList.toggle('on', showBrowser.checked);
      document.getElementById('showBrowserText').textContent = showBrowser.checked
        ? 'Browser: Tampil'
        : 'Browser: Background';
    }

    const autoDl = document.getElementById('toggleAutoDownload');
    autoDl.checked = Boolean(s.autoDownload);
    document.getElementById('pillAutoDownload').classList.toggle('on', autoDl.checked);
    document.getElementById('autoDownloadText').textContent = autoDl.checked
      ? 'Auto Download: ON'
      : 'Download: Manual';

    const mp = document.getElementById('masterPrompt');
    if (!promptModeInitialized) {
      promptModeInitialized = true;
      promptEditing = !(s.masterPrompt && s.masterPrompt.trim().length > 0);
    }
    if (!promptEditing && document.activeElement !== mp) {
      mp.value = s.masterPrompt || '';
    }
    updatePromptToolbarUI();

    const modelId = s.defaultModel || 'omniflash-1.2';
    const preset = getPreset(modelId);
    const selModel = document.getElementById('selModel');
    if (selModel) selModel.value = preset ? preset.id : modelId;

    const dur = preset?.defaultDuration || s.defaultDuration || 10;
    const ratio = preset?.defaultAspectRatio || s.defaultAspectRatio || '9:16';
    const res = preset?.defaultResolution || s.defaultResolution || '720p';
    const cr = preset?.defaultCredits || s.defaultCreditsCost || 30;

    const elRatio = document.getElementById('specRatio');
    if (elRatio) elRatio.textContent = ratio === '9:16' ? 'Portrait (9:16)' : ratio;
    const elDur = document.getElementById('specDuration');
    if (elDur) elDur.textContent = `${dur} detik`;
    const elRes = document.getElementById('specResolution');
    if (elRes) elRes.textContent = res;
    const elOut = document.getElementById('specOutput');
    if (elOut) elOut.textContent = 'Output x1';
    document.getElementById('renderSummaryBadge').textContent = `${cr} kredit / video`;
  }

  async function patchSettings(patch) {
    const merged = { ...state.settings, ...patch };
    state.settings = await App().UpdateSettings(merged);
    syncControlsFromSettings();
    if (currentView === 'studio') updateBatchBar();
  }

  // --- VIEW 1: HOME ACCOUNTS ---
  function renderHomeAccounts() {
    const grid = document.getElementById('homeAccountsGrid');
    const cardsHtml = (state.accounts || [])
      .map((acc) => {
        const st = ACC_STATUS[acc.status] || ACC_STATUS.idle;
        const isLoggedIn = acc.status === 'logged_in';
        const isLoggingIn = acc.status === 'logging_in';
        const displayTitle = acc.email || acc.name;
        const hasCredits = Boolean(acc.creditsSynced);
        const creditDisplay = hasCredits
          ? `${Number(acc.credits || 0).toLocaleString('id-ID')}`
          : '—';
        const resetLine = acc.creditResetInfo
          ? escapeHtml(acc.creditResetInfo)
          : hasCredits
          ? 'Reset: klik Sync untuk cek'
          : 'Klik Sync untuk baca kredit Flow';

        return `
          <div class="acc-card" data-open-acc="${acc.id}">
            <div class="acc-card-top">
              <div class="acc-card-identity">
                <span class="acc-dot" style="background:${acc.color || '#6366f1'}"></span>
                <div class="acc-card-name" title="${escapeHtml(displayTitle)}">${escapeHtml(displayTitle)}</div>
              </div>
              <span class="badge ${st.cls}">${st.label}</span>
            </div>

            <div class="acc-credits-row">
              <div style="min-width:0;">
                <div class="acc-credits-val ${hasCredits ? '' : 'unsynced'}">${creditDisplay}</div>
                <div class="acc-credits-lbl">Sisa Kredit Flow</div>
                <div class="acc-reset-info" title="${resetLine}">${resetLine}</div>
              </div>
              <button type="button" class="btn btn-ghost btn-sm" data-acc-act="edit" data-id="${acc.id}">Edit</button>
            </div>

            <div class="acc-card-actions">
              ${
                isLoggedIn
                  ? `<button type="button" class="btn btn-primary" data-acc-act="open" data-id="${acc.id}">Masuk Studio →</button>
                     <button type="button" class="btn btn-ghost" data-acc-act="sync" data-id="${acc.id}">Sync</button>`
                  : `<button type="button" class="btn btn-primary" data-acc-act="login" data-id="${acc.id}" ${isLoggingIn ? 'disabled' : ''}>
                       ${isLoggingIn ? 'Menunggu Login...' : 'Login Flow'}
                     </button>
                     <button type="button" class="btn btn-ghost" data-acc-act="open" data-id="${acc.id}">Masuk</button>`
              }
              <button type="button" class="btn btn-ghost btn-icon-del" data-acc-act="delete" data-id="${acc.id}" title="Hapus akun">×</button>
            </div>
          </div>`;
      })
      .join('');

    grid.innerHTML =
      cardsHtml +
      `<button type="button" class="add-card-tile" id="tileAddAccount">
         <span class="plus">+</span>
         <span>Tambah Akun Google Flow</span>
       </button>`;
  }

  // --- VIEW 2: STUDIO HEADER & 5 MINIMALIST CARDS ---
  function renderStudioHeader() {
    const acc =
      (state.accounts || []).find((a) => a.id === state.activeAccountId) ||
      (state.accounts || [])[0];
    if (!acc) {
      document.getElementById('studioAccDot').style.background = '#6366f1';
      document.getElementById('studioAccName').textContent =
        state.settings.mode === 'demo' ? 'Demo Account' : 'Belum ada akun';
      document.getElementById('studioAccCredits').textContent =
        state.settings.mode === 'demo' ? '∞ kredit' : '— kredit';
      return;
    }
    document.getElementById('studioAccDot').style.background = acc.color || '#6366f1';
    document.getElementById('studioAccName').textContent = acc.email || acc.name;
    const crText = acc.creditsSynced ? `${acc.credits} kredit` : 'Belum sync';
    document.getElementById('studioAccCredits').textContent = acc.creditResetInfo
      ? `${crText} • ${acc.creditResetInfo}`
      : crText;
  }

  function updateBatchBar() {
    const ready = (state.cards || []).filter((c) => c.imagePath || (c.prompt && c.prompt.trim()));
    const done = (state.cards || []).filter((c) => c.status === 'completed' && c.videoFileName);
    const costEach = Number(state.settings.defaultCreditsCost) || 15;
    const totalCost = ready.length * costEach;

    document.getElementById('batchInfo').textContent = `${ready.length} kartu siap • est. ${totalCost} kredit`;

    const dlAllBtn = document.getElementById('btnDownloadAll');
    dlAllBtn.classList.toggle('hidden', done.length === 0);
    dlAllBtn.textContent = `Download All (${done.length})`;

    const stopBtn = document.getElementById('btnStopQueue');
    const genAllBtn = document.getElementById('btnGenerateAll');
    if (state.queue?.isRunning) {
      stopBtn.classList.remove('hidden');
      genAllBtn.disabled = true;
      genAllBtn.textContent = `Proses Kartu #${state.queue.currentSlot || '-'}...`;
    } else {
      stopBtn.classList.add('hidden');
      genAllBtn.disabled = false;
      genAllBtn.textContent =
        ready.length > 0 ? `Generate All (${ready.length})` : 'Generate All';
    }
  }

  function cardStateText(card) {
    if (card.status === 'running') return `${card.progress || 0}%`;
    if (card.status === 'queued') return 'Antre';
    if (card.status === 'completed') return card.downloaded ? 'Tersimpan' : 'Selesai';
    if (card.status === 'error') return 'Gagal';
    return 'Siap';
  }

  function buildCardHtml(card) {
    const isBusy = card.status === 'running' || card.status === 'queued';
    const isDone = card.status === 'completed' && Boolean(card.videoFileName);
    const hasProgress = isBusy || card.status === 'error';
    const isOverridden = Boolean(card.promptOverride && card.promptOverride.trim());
    const masterText = state.settings.masterPrompt || '';

    return `
      <article class="scene-card state-${card.status} ${focusedSlot === card.slot ? 'focused-paste' : ''}" data-slot="${card.slot}">
        <div class="card-top">
          <span class="card-num">Kartu ${card.slot}</span>
          <span class="card-state st-${card.status}" data-role="state-text">${cardStateText(card)}</span>
        </div>

        <div class="drop-zone" data-role="drop-zone" data-slot="${card.slot}" tabindex="0">
          ${
            card.imageUrl
              ? `<img src="${card.imageUrl}" alt="Kartu ${card.slot}" />
                 <button type="button" class="img-clear" data-card-act="remove-img" data-slot="${card.slot}" title="Hapus gambar">×</button>`
              : `<div class="drop-hint"><strong>Paste (Ctrl+V)</strong>atau klik / drop gambar</div>`
          }
          <input type="file" accept="image/*" class="hidden" data-role="file-input" data-slot="${card.slot}" />
        </div>

        <div class="detected-prompt">
          <div class="detected-prompt-label" data-role="prompt-label">
            ${isOverridden ? 'Prompt khusus kartu ini' : 'Ditarik dari Prompt Utama'}
          </div>
          <textarea
            rows="2"
            data-role="card-prompt"
            data-slot="${card.slot}"
            placeholder="${escapeHtml(masterText || 'Isi prompt di kolom atas...')}"
          >${escapeHtml(isOverridden ? card.promptOverride : masterText)}</textarea>
        </div>

        <div class="card-progress ${hasProgress ? '' : 'hidden'}" data-role="progress-wrap">
          <div class="progress-bar"><div class="progress-fill" data-role="progress-fill" style="width:${card.progress || 0}%"></div></div>
          <div class="progress-msg ${card.status === 'error' ? 'err' : ''}" data-role="progress-msg">${escapeHtml(card.statusMessage || '')}</div>
        </div>

        <div class="card-video ${isDone && card.videoUrl ? '' : 'hidden'}" data-role="video-wrap">
          <video controls muted playsinline src="${card.videoUrl || ''}" data-role="video-el"></video>
        </div>

        <div class="card-actions" data-role="actions">
          ${
            isBusy
              ? `<button type="button" class="btn btn-danger" data-card-act="cancel" data-slot="${card.slot}">Batal</button>`
              : `<button type="button" class="btn btn-primary" data-card-act="generate" data-slot="${card.slot}">Generate</button>`
          }
          <button type="button" class="btn btn-ghost" data-card-act="preview" data-slot="${card.slot}" ${isDone && card.videoUrl ? '' : 'disabled'}>Preview</button>
          <button type="button" class="btn ${card.downloaded ? 'btn-success' : 'btn-ghost'}" data-card-act="download" data-slot="${card.slot}" ${isDone ? '' : 'disabled'}>
            ${card.downloaded ? 'Saved' : 'Download'}
          </button>
          <button type="button" class="btn btn-ghost btn-icon" data-card-act="open-folder" data-slot="${card.slot}" title="Buka folder video tersimpan">
            <svg width="14" height="14" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true"><path d="M22 19a2 2 0 0 1-2 2H4a2 2 0 0 1-2-2V5a2 2 0 0 1 2-2h5l2 3h9a2 2 0 0 1 2 2z"/></svg>
          </button>
        </div>
      </article>
    `;
  }

  function renderCardsFull() {
    document.getElementById('cardsGrid').innerHTML = (state.cards || []).map(buildCardHtml).join('');
  }

  function patchCardsInPlace() {
    const masterText = state.settings.masterPrompt || '';
    for (const card of state.cards || []) {
      const el = document.querySelector(`.scene-card[data-slot="${card.slot}"]`);
      if (!el) {
        renderCardsFull();
        return;
      }

      el.className = `scene-card state-${card.status} ${focusedSlot === card.slot ? 'focused-paste' : ''}`;
      const stEl = el.querySelector('[data-role="state-text"]');
      stEl.className = `card-state st-${card.status}`;
      stEl.textContent = cardStateText(card);

      // Image
      const dz = el.querySelector('[data-role="drop-zone"]');
      const curSrc = dz.querySelector('img')?.getAttribute('src') || '';
      if ((card.imageUrl || '') !== curSrc) {
        const fileInput = dz.querySelector('input[type="file"]');
        dz.innerHTML = card.imageUrl
          ? `<img src="${card.imageUrl}" alt="Kartu ${card.slot}" />
             <button type="button" class="img-clear" data-card-act="remove-img" data-slot="${card.slot}" title="Hapus gambar">×</button>`
          : `<div class="drop-hint"><strong>Paste (Ctrl+V)</strong>atau klik / drop gambar</div>`;
        dz.appendChild(fileInput);
      }

      // Detected prompt sync
      const isOverridden = Boolean(card.promptOverride && card.promptOverride.trim());
      const pLbl = el.querySelector('[data-role="prompt-label"]');
      pLbl.textContent = isOverridden ? 'Prompt khusus kartu ini' : 'Ditarik dari Prompt Utama';
      const ta = el.querySelector('[data-role="card-prompt"]');
      if (document.activeElement !== ta) {
        ta.placeholder = masterText || 'Isi prompt di kolom atas...';
        ta.value = isOverridden ? card.promptOverride : masterText;
      }

      // Progress
      const isBusy = card.status === 'running' || card.status === 'queued';
      const pWrap = el.querySelector('[data-role="progress-wrap"]');
      pWrap.classList.toggle('hidden', !(isBusy || card.status === 'error'));
      el.querySelector('[data-role="progress-fill"]').style.width = `${card.progress || 0}%`;
      const pMsg = el.querySelector('[data-role="progress-msg"]');
      pMsg.className = `progress-msg ${card.status === 'error' ? 'err' : ''}`;
      pMsg.textContent = card.statusMessage || '';

      // Video
      const isDone = card.status === 'completed' && Boolean(card.videoFileName);
      const vWrap = el.querySelector('[data-role="video-wrap"]');
      const vEl = el.querySelector('[data-role="video-el"]');
      vWrap.classList.toggle('hidden', !(isDone && card.videoUrl));
      if (isDone && card.videoUrl && vEl.getAttribute('src') !== card.videoUrl) {
        vEl.setAttribute('src', card.videoUrl);
      }

      // Buttons
      el.querySelector('[data-role="actions"]').innerHTML = `
        ${
          isBusy
            ? `<button type="button" class="btn btn-danger" data-card-act="cancel" data-slot="${card.slot}">Batal</button>`
            : `<button type="button" class="btn btn-primary" data-card-act="generate" data-slot="${card.slot}">Generate</button>`
        }
        <button type="button" class="btn btn-ghost" data-card-act="preview" data-slot="${card.slot}" ${isDone && card.videoUrl ? '' : 'disabled'}>Preview</button>
        <button type="button" class="btn ${card.downloaded ? 'btn-success' : 'btn-ghost'}" data-card-act="download" data-slot="${card.slot}" ${isDone ? '' : 'disabled'}>
          ${card.downloaded ? 'Saved' : 'Download'}
        </button>
        <button type="button" class="btn btn-ghost btn-icon" data-card-act="open-folder" data-slot="${card.slot}" title="Buka folder video tersimpan">
          <svg width="14" height="14" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true"><path d="M22 19a2 2 0 0 1-2 2H4a2 2 0 0 1-2-2V5a2 2 0 0 1 2-2h5l2 3h9a2 2 0 0 1 2 2z"/></svg>
        </button>`;
    }
  }

  // --- Live Mini Terminal ---
  function setTerminalStatus(text, isActive = false) {
    const badge = document.getElementById('termBadge');
    const dot = document.getElementById('termDot');
    if (badge) badge.textContent = text;
    if (dot) dot.classList.toggle('active', Boolean(isActive));
  }

  function renderStatusBar() {
    const body = document.getElementById('termBody');
    if (!body) return;
    if (!state.logs || state.logs.length === 0) {
      body.innerHTML = `<div class="term-line term-info"><span class="term-time">[--:--:--]</span><span>Flow Studio siap. Semua proses Login, Sync kredit, &amp; Generate video muncul live di sini.</span></div>`;
      return;
    }
    // Display chronologically (oldest -> newest at bottom, auto-scroll to bottom like a real terminal)
    const ordered = [...state.logs].reverse();
    body.innerHTML = ordered
      .map(
        (l) =>
          `<div class="term-line term-${l.level || 'info'}"><span class="term-time">[${escapeHtml(
            l.time
          )}]</span><span>${escapeHtml(l.message)}</span></div>`
      )
      .join('');
    body.scrollTop = body.scrollHeight;

    if (state.queue?.isRunning) {
      setTerminalStatus(`Generating Kartu #${state.queue.currentSlot || '-'}`, true);
    } else {
      const latest = state.logs[0];
      if (latest?.level === 'error') setTerminalStatus('Error', false);
      else if (latest?.level === 'success') setTerminalStatus('Selesai', false);
      else setTerminalStatus('Aktif', false);
    }
  }

  function renderLogModalIfOpen() {
    // Kept as no-op compatibility hook since Live Terminal is always visible
  }

  // --- Image Upload ---
  async function uploadImageToCard(slot, file) {
    const b64 = await fileToBase64(file);
    const card = await App().UploadCardImage(Number(slot), file.name || `paste_${Date.now()}.png`, b64);
    const idx = state.cards.findIndex((c) => c.slot === Number(slot));
    if (idx !== -1) state.cards[idx] = card;
    patchCardsInPlace();
    updateBatchBar();
  }

  // --- Modal Helpers ---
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
    document.getElementById('accountModal').classList.remove('hidden');
    document.getElementById('accName').focus();
  }

  let previewSlot = null;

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
    document.getElementById('setHeadless').checked = state.settings.headlessGenerate !== false;
    document.getElementById('setAutoRotate').checked = Boolean(state.settings.autoRotateAccount);
    document.getElementById('setChromePath').value = state.settings.chromePath || '';
    document.getElementById('setDelaySec').value = String(state.settings.delayBetweenCardsSec ?? 2);
    document.getElementById('detectedChromeHint').textContent = state.detectedChrome
      ? `Terdeteksi: ${state.detectedChrome}`
      : 'Chrome/Edge tidak terdeteksi otomatis';
    document.getElementById('setFlowConfig').value = JSON.stringify(state.flowConfig || {}, null, 2);
    document.getElementById('settingsModal').classList.remove('hidden');
  }

  // --- Event Binding ---
  function bindEvents() {
    // Mode switch (Live / Demo)
    document.querySelectorAll('.seg-btn').forEach((btn) => {
      btn.addEventListener('click', async () => {
        const mode = btn.dataset.mode;
        await patchSettings({ mode });
        toast(mode === 'demo' ? 'Mode Demo aktif (tanpa kredit).' : 'Mode Live Google Flow aktif.');
      });
    });

    // Home actions
    document.getElementById('btnAddAccount').addEventListener('click', () => openAccountModal());
    document.getElementById('btnSyncAll').addEventListener('click', async () => {
      const btn = document.getElementById('btnSyncAll');
      btn.disabled = true;
      btn.textContent = 'Syncing...';
      toast('Membaca kredit & tanggal reset semua akun di background...');
      try {
        const count = await App().SyncAllAccounts();
        toast(`Sync selesai (${count} akun aktif).`, 'success');
      } catch (err) {
        toast(errMsg(err), 'error');
      } finally {
        btn.disabled = false;
        btn.textContent = 'Sync Semua';
      }
    });
    document.getElementById('btnHomeOpenFolder')?.addEventListener('click', () => App().OpenDownloadsFolder());
    document.getElementById('btnHomeSettings').addEventListener('click', openSettingsModal);
    document.getElementById('btnStudioSettings').addEventListener('click', openSettingsModal);

    document.getElementById('homeAccountsGrid').addEventListener('click', async (e) => {
      if (e.target.closest('#tileAddAccount')) {
        openAccountModal();
        return;
      }
      const actBtn = e.target.closest('[data-acc-act]');
      if (actBtn) {
        e.stopPropagation();
        const act = actBtn.dataset.accAct;
        const id = actBtn.dataset.id;
        const acc = state.accounts.find((a) => a.id === id);
        if (!acc) return;
        try {
          if (act === 'login') {
            toast(`Membuka Chrome untuk login "${acc.name}"... Akan tertutup otomatis saat selesai.`);
            await App().LaunchAccount(id);
          } else if (act === 'open') {
            await openAccountStudio(id);
          } else if (act === 'sync') {
            toast(`Mengecek kredit "${acc.name}" di background...`);
            const res = await App().CheckAccount(id);
            toast(res.message, res.loggedIn ? 'success' : 'info');
          } else if (act === 'edit') {
            openAccountModal(acc);
          } else if (act === 'delete') {
            if (!confirm(`Hapus akun "${acc.name}"?`)) return;
            state.activeAccountId = await App().DeleteAccount(id);
            renderHomeAccounts();
          }
        } catch (err) {
          toast(errMsg(err), 'error');
        }
        return;
      }
      const card = e.target.closest('[data-open-acc]');
      if (card) {
        await openAccountStudio(card.dataset.openAcc);
      }
    });

    // Account form
    document.getElementById('accountForm').addEventListener('submit', async (e) => {
      e.preventDefault();
      const editId = document.getElementById('accEditId').value;
      const rawName = document.getElementById('accName').value.trim();
      const rawCredits = document.getElementById('accCredits').value.trim();
      const payload = {
        name: rawName,
        email: rawName.includes('@') ? rawName : '',
        credits: rawCredits === '' ? -1 : Number(rawCredits),
        creditResetInfo: document.getElementById('accResetInfo').value.trim(),
        notes: ''
      };
      try {
        if (editId) {
          await App().UpdateAccount(editId, payload);
        } else {
          const res = await App().AddAccount(payload);
          state.activeAccountId = res.activeAccountId;
          toast(`Akun "${res.account.name}" ditambahkan. Klik "Login Flow" untuk login sekali.`, 'success');
        }
        document.getElementById('accountModal').classList.add('hidden');
      } catch (err) {
        toast(errMsg(err), 'error');
      }
    });

    // Studio header buttons
    document.getElementById('btnBackHome').addEventListener('click', () => showView('home'));
    document.getElementById('btnOpenFolder').addEventListener('click', () => App().OpenDownloadsFolder());

    document.getElementById('btnStudioLogin').addEventListener('click', async () => {
      if (!state.activeAccountId) return toast('Pilih akun terlebih dahulu.', 'error');
      try {
        toast('Membuka Chrome untuk login... Akan tertutup otomatis saat berhasil.');
        await App().LaunchAccount(state.activeAccountId);
      } catch (err) {
        toast(errMsg(err), 'error');
      }
    });

    document.getElementById('btnStudioSync').addEventListener('click', async () => {
      if (!state.activeAccountId) return toast('Pilih akun terlebih dahulu.', 'error');
      try {
        toast('Sinkronisasi kredit di background...');
        const res = await App().CheckAccount(state.activeAccountId);
        toast(res.message, res.loggedIn ? 'success' : 'info');
      } catch (err) {
        toast(errMsg(err), 'error');
      }
    });

    const showBrowserEl = document.getElementById('toggleShowBrowser');
    if (showBrowserEl) {
      showBrowserEl.addEventListener('change', (e) => {
        patchSettings({ headlessGenerate: !e.target.checked });
      });
    }

    document.getElementById('toggleAutoDownload').addEventListener('change', (e) => {
      patchSettings({ autoDownload: e.target.checked });
    });

    // Master Prompt toolbar: Tulis, Edit, Simpan -> auto-syncs to all 5 cards!
    const masterPromptEl = document.getElementById('masterPrompt');
    document.getElementById('btnPromptWrite')?.addEventListener('click', () => {
      promptEditing = true;
      promptModeInitialized = true;
      masterPromptEl.value = '';
      updatePromptToolbarUI();
      masterPromptEl.focus();
      toast('Mode Tulis aktif — ketik atau paste prompt baru lalu klik Simpan.');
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
        toast('Prompt disimpan & ditarik ke semua 5 kartu!', 'success');
      } catch (err) {
        toast(errMsg(err), 'error');
      }
    });

    masterPromptEl.addEventListener('input', (e) => {
      const val = e.target.value;
      state.settings.masterPrompt = val;
      syncMasterPromptPreviewToCards(val);
      clearTimeout(masterPromptTimer);
      masterPromptTimer = setTimeout(() => {
        patchSettings({ masterPrompt: val });
      }, 450);
    });

    // Render dropdown (only 2 Flow presets: Omni 1.2 Flash & Veo 3.1 - Lite with locked specs!)
    document.getElementById('selModel')?.addEventListener('change', (e) => {
      const model = e.target.value;
      const preset = getPreset(model);
      patchSettings({
        defaultModel: preset ? preset.id : model,
        defaultDuration: preset?.defaultDuration || 10,
        defaultCreditsCost: preset?.defaultCredits || 30,
        defaultAspectRatio: preset?.defaultAspectRatio || '9:16',
        defaultResolution: preset?.defaultResolution || '720p'
      });
    });

    document.getElementById('btnPreviewFolder').addEventListener('click', () => App().OpenDownloadsFolder());
    document.getElementById('btnPreviewDownload').addEventListener('click', async () => {
      if (!previewSlot) return;
      try {
        const p = await App().DownloadCard(previewSlot);
        toast(`Tersimpan: ${p}`, 'success');
      } catch (err) {
        toast(errMsg(err), 'error');
      }
    });

    // Queue actions
    document.getElementById('btnGenerateAll').addEventListener('click', async () => {
      try {
        await App().StartQueueAll();
      } catch (err) {
        toast(errMsg(err), 'error');
      }
    });
    document.getElementById('btnStopQueue').addEventListener('click', () => App().StopQueue());
    document.getElementById('btnDownloadAll').addEventListener('click', async () => {
      const n = await App().DownloadAllCompleted();
      toast(n > 0 ? `${n} video tersimpan ke folder downloads.` : 'Belum ada video selesai.', n > 0 ? 'success' : 'info');
    });

    // Settings modal
    document.getElementById('btnPickFolder').addEventListener('click', async () => {
      const dir = await App().PickDownloadFolder();
      if (dir) document.getElementById('setDownloadDir').value = dir;
    });

    document.getElementById('btnSaveSettings').addEventListener('click', async () => {
      try {
        const parsedFlow = JSON.parse(document.getElementById('setFlowConfig').value);
        await patchSettings({
          downloadDir: document.getElementById('setDownloadDir').value.trim(),
          headlessGenerate: document.getElementById('setHeadless').checked,
          autoRotateAccount: document.getElementById('setAutoRotate').checked,
          chromePath: document.getElementById('setChromePath').value.trim(),
          delayBetweenCardsSec: Number(document.getElementById('setDelaySec').value) || 0
        });
        state.flowConfig = await App().SaveFlowConfig(parsedFlow);
        document.getElementById('settingsModal').classList.add('hidden');
        toast('Settings disimpan.', 'success');
      } catch (err) {
        toast(`Gagal simpan: ${errMsg(err)}`, 'error');
      }
    });

    // Live Mini Terminal controls
    const toggleTerminal = () => {
      const term = document.getElementById('liveTerminal');
      const collapsed = term.classList.toggle('collapsed');
      document.body.classList.toggle('term-collapsed', collapsed);
      document.getElementById('btnTermToggle').textContent = collapsed ? 'Tampilkan' : 'Sembunyikan';
    };
    document.getElementById('btnTermToggle').addEventListener('click', (e) => {
      e.stopPropagation();
      toggleTerminal();
    });
    document.getElementById('termHeader').addEventListener('click', toggleTerminal);
    document.getElementById('btnTermClear').addEventListener('click', (e) => {
      e.stopPropagation();
      state.logs = [];
      renderStatusBar();
      setTerminalStatus('Standby', false);
    });

    // Close modals
    document.querySelectorAll('[data-close]').forEach((btn) => {
      btn.addEventListener('click', () => {
        const id = btn.dataset.close;
        document.getElementById(id).classList.add('hidden');
        if (id === 'previewModal') {
          const v = document.getElementById('previewVideoEl');
          v.pause();
          v.removeAttribute('src');
        }
      });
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
            await App().RemoveCardImage(slot);
          } else if (act === 'generate') {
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
      }
    });

    // Optional per-card prompt override
    grid.addEventListener('input', (e) => {
      if (!e.target.matches('[data-role="card-prompt"]')) return;
      const slot = Number(e.target.dataset.slot);
      const val = e.target.value;
      const master = state.settings.masterPrompt || '';
      const overrideVal = val.trim() === master.trim() ? '' : val;
      clearTimeout(overrideTimers.get(slot));
      overrideTimers.set(
        slot,
        setTimeout(() => {
          App().UpdateCardPromptOverride(slot, overrideVal).catch(() => {});
        }, 320)
      );
    });

    // Drag & Drop images
    grid.addEventListener('dragover', (e) => {
      const dz = e.target.closest('[data-role="drop-zone"]');
      if (!dz) return;
      e.preventDefault();
      dz.classList.add('dragover');
    });
    grid.addEventListener('dragleave', (e) => {
      const dz = e.target.closest('[data-role="drop-zone"]');
      if (dz) dz.classList.remove('dragover');
    });
    grid.addEventListener('drop', async (e) => {
      const dz = e.target.closest('[data-role="drop-zone"]');
      if (!dz) return;
      e.preventDefault();
      dz.classList.remove('dragover');
      const file = Array.from(e.dataTransfer.files || []).find((f) => f.type.startsWith('image/'));
      if (file) await uploadImageToCard(dz.dataset.slot, file);
    });

    // Global Smart Paste (Ctrl+V) in Studio view
    document.addEventListener('paste', async (e) => {
      if (currentView !== 'studio') return;
      const items = Array.from(e.clipboardData?.items || []);
      const imgItem = items.find((it) => it.type && it.type.startsWith('image/'));
      if (!imgItem) return;

      e.preventDefault();
      const file = imgItem.getAsFile();
      if (!file) return;

      let targetSlot = null;
      const focusedCard = focusedSlot ? state.cards.find((c) => c.slot === focusedSlot) : null;
      const activeInDrop = document.activeElement?.matches('[data-role="drop-zone"]');

      if (activeInDrop && focusedSlot) {
        targetSlot = focusedSlot;
      } else if (focusedCard && !focusedCard.imageUrl) {
        targetSlot = focusedCard.slot;
      } else {
        const nextEmpty = state.cards.find((c) => !c.imageUrl);
        targetSlot = nextEmpty ? nextEmpty.slot : focusedSlot || 1;
      }

      try {
        await uploadImageToCard(targetSlot, file);
        const afterEmpty = state.cards.find((c) => !c.imageUrl && c.slot !== targetSlot);
        if (afterEmpty) {
          focusedSlot = afterEmpty.slot;
          document.querySelectorAll('.scene-card').forEach((c) => {
            c.classList.toggle('focused-paste', Number(c.dataset.slot) === focusedSlot);
          });
        }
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
