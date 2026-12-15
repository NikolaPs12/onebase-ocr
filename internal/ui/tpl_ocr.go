package ui

const tplOCR = `
{{define "page-ocr"}}
{{template "head" .}}{{template "nav" .}}
<main style="max-width:1180px">
<h2>{{t $.Lang "Обработка данных"}}</h2>

<div class="card">
  {{if $.IsAdmin}}
  <div id="ob-local-models-panel" style="border:1px solid #cbd5e1;border-radius:8px;padding:10px 12px;background:#f8fafc;margin-bottom:14px">
    <div style="display:flex;justify-content:space-between;align-items:center;gap:8px;flex-wrap:wrap;margin-bottom:8px">
      <div style="font-weight:700;font-size:13.5px;color:#0f172a">{{t $.Lang "Локальные нейросети ПК (активна только одна за раз)"}}</div>
      <div style="display:flex;gap:6px;align-items:center">
        <span id="ob-lm-status-msg" style="font-size:12px;color:#475569"></span>
        <button type="button" class="btn" id="ob-lm-refresh" style="padding:4px 10px;font-size:12px">{{t $.Lang "Обновить"}}</button>
        <button type="button" class="btn" id="ob-lm-stop-all" style="padding:4px 10px;font-size:12px">{{t $.Lang "Выгрузить все"}}</button>
      </div>
    </div>
    <div id="ob-local-models-rows" style="display:flex;gap:10px;flex-wrap:wrap;align-items:center;font-size:13px"></div>
  </div>
  {{end}}
  <form id="ob-ocr-form" action="/ui/ocr/recognize" method="post" enctype="multipart/form-data" style="display:flex;flex-direction:column;gap:14px">
    <div style="display:grid;grid-template-columns:repeat(auto-fit,minmax(320px,1fr));gap:14px">
      <!-- Раздел 1: Выписка текста (OCR) -->
      <div style="border:1px solid #cbd5e1;border-radius:8px;padding:12px;background:#f8fafc">
        <div style="font-weight:700;font-size:14px;color:#0f172a;margin-bottom:8px">{{t $.Lang "1. Выписка текста (OCR)"}}</div>
        {{if $.IsAdmin}}
        <div style="display:flex;gap:16px;margin-bottom:10px;font-size:13px">
          <label style="cursor:pointer"><input type="radio" name="ocr_mode" value="local" checked> {{t $.Lang "Локально (PaddleOCR-VL-1.6)"}}</label>
          <label style="cursor:pointer"><input type="radio" name="ocr_mode" value="api"> {{t $.Lang "Через API"}}</label>
        </div>

        <div id="ob-ocr-local-box" style="display:flex;flex-direction:column;gap:8px;font-size:13px">
          <div>
            <label style="display:block;color:#475569;margin-bottom:3px">{{t $.Lang "Локальная OCR-модель"}}</label>
            <input type="text" id="ob-ocr-local-model" value="paddleocr-vl-1.6" list="ob-ocr-models-list" style="width:100%;padding:6px 8px;border:1px solid #cbd5e1;border-radius:6px;box-sizing:border-box">
            <datalist id="ob-ocr-models-list">
              <option value="paddleocr-vl-1.6"></option>
              {{range .LocalModels}}{{if .IsOCR}}<option value="{{.ID}}"></option>{{end}}{{end}}
            </datalist>
          </div>
          <div>
            <label style="display:block;color:#475569;margin-bottom:3px">{{t $.Lang "Локальный URL (LM Studio / Ollama / llama.cpp)"}}</label>
            <input type="text" id="ob-ocr-local-url" value="http://127.0.0.1:1234/v1" style="width:100%;padding:6px 8px;border:1px solid #cbd5e1;border-radius:6px;box-sizing:border-box">
          </div>
        </div>

        <div id="ob-ocr-api-box" style="display:none;flex-direction:column;gap:8px;font-size:13px">
          <div>
            <label style="display:block;color:#475569;margin-bottom:3px">{{t $.Lang "Провайдер API"}}</label>
            <select id="ob-ocr-api-provider" style="width:100%;padding:6px 8px;border:1px solid #cbd5e1;border-radius:6px;box-sizing:border-box">
              <option value="openai">OpenAI</option>
              <option value="gemini">Google Gemini</option>
              <option value="anthropic">Anthropic</option>
              <option value="compatible">OpenAI-совместимый API</option>
            </select>
          </div>
          <div>
            <label style="display:block;color:#475569;margin-bottom:3px">{{t $.Lang "API-ключ"}}</label>
            <input type="password" id="ob-ocr-api-key" autocomplete="off" placeholder="sk-..." style="width:100%;padding:6px 8px;border:1px solid #cbd5e1;border-radius:6px;box-sizing:border-box">
          </div>
          <div style="display:grid;grid-template-columns:1fr 1fr;gap:8px">
            <div>
              <label style="display:block;color:#475569;margin-bottom:3px">{{t $.Lang "Модель"}}</label>
              <input type="text" id="ob-ocr-api-model" placeholder="gpt-4o-mini" style="width:100%;padding:6px 8px;border:1px solid #cbd5e1;border-radius:6px;box-sizing:border-box">
            </div>
            <div>
              <label style="display:block;color:#475569;margin-bottom:3px">{{t $.Lang "Base URL (необязательно)"}}</label>
              <input type="text" id="ob-ocr-api-url" placeholder="https://api.openai.com/v1" style="width:100%;padding:6px 8px;border:1px solid #cbd5e1;border-radius:6px;box-sizing:border-box">
            </div>
          </div>
        </div>
        {{else}}
        <div style="font-size:12.5px;color:#475569;margin-bottom:8px">{{t $.Lang "Используются настроенные администратором параметры модели и подключения."}}</div>
        {{end}}
        <div style="margin-top:8px;font-size:13px">
          <label style="display:block;color:#475569;margin-bottom:4px">{{t $.Lang "Режим обработки"}}</label>
          <div style="display:flex;gap:14px;flex-wrap:wrap">
            <label style="cursor:pointer"><input type="radio" name="ocr_quality" value="fast"> {{t $.Lang "Быстрый"}}</label>
            <label style="cursor:pointer"><input type="radio" name="ocr_quality" value="medium" checked> {{t $.Lang "Средний"}}</label>
            <label style="cursor:pointer"><input type="radio" name="ocr_quality" value="slow"> {{t $.Lang "Долгий"}}</label>
          </div>
          <div style="font-size:12px;color:#64748b;margin-top:4px">{{t $.Lang "От выбранной скорости зависит качество обработки: чем дольше режим, тем выше точность распознавания."}}</div>
        </div>
        <div style="margin-top:8px;font-size:13px">
          <label style="display:block;color:#475569;margin-bottom:4px">{{t $.Lang "Профиль документов"}}</label>
          <div style="display:flex;gap:14px;flex-wrap:wrap">
            <label style="cursor:pointer"><input type="radio" name="profile" value="ru" checked> RU (РФ)</label>
            <label style="cursor:pointer"><input type="radio" name="profile" value="md"> MD (Молдова: RU/RO)</label>
            <label style="cursor:pointer"><input type="radio" name="profile" value="auto"> Auto</label>
          </div>
        </div>
      </div>

      <!-- Раздел 2: Обработка данных (разбор в JSON и сверка) -->
      <div style="border:1px solid #cbd5e1;border-radius:8px;padding:12px;background:#f8fafc">
        <div style="font-weight:700;font-size:14px;color:#0f172a;margin-bottom:8px">{{t $.Lang "2. Обработка данных (разбор и сверка)"}}</div>
        <div style="display:flex;gap:14px;flex-wrap:wrap;margin-bottom:10px;font-size:13px">
          <label style="cursor:pointer"><input type="radio" name="analysis_mode" value="algo" checked> {{t $.Lang "По алгоритму (быстро, без ИИ)"}}</label>
          {{if $.IsAdmin}}
          <label style="cursor:pointer"><input type="radio" name="analysis_mode" value="local"> {{t $.Lang "Локально (нейронка на ПК)"}}</label>
          <label style="cursor:pointer"><input type="radio" name="analysis_mode" value="api"> {{t $.Lang "Через API"}}</label>
          {{else}}
          <label style="cursor:pointer"><input type="radio" name="analysis_mode" value="stored"> {{t $.Lang "Штатный ИИ-разбор (по настройкам базы)"}}</label>
          {{end}}
        </div>

        <div id="ob-an-algo-box" style="display:flex;flex-direction:column;gap:6px;font-size:12.5px;color:#334155;background:#eef6ff;border:1px solid #bfdbfe;border-radius:6px;padding:10px">
          <div><b>{{t $.Lang "Алгоритмический разбор в JSON и Excel"}}</b></div>
          <div>{{t $.Lang "Разбирает таблицы (HTML/Markdown/TSV/CSV) и реквизиты документов РФ (УПД, ТОРГ-12, счёт, акт) за миллисекунды без второй нейросети и без галлюцинаций."}}</div>
        </div>

        {{if $.IsAdmin}}
        <div id="ob-an-local-box" style="display:none;flex-direction:column;gap:8px;font-size:13px">
          <div>
            <label style="display:block;color:#475569;margin-bottom:3px">{{t $.Lang "Локальная модель на ПК"}}</label>
            <div style="display:flex;gap:6px">
              <select id="ob-an-local-select" style="flex:1;padding:6px 8px;border:1px solid #cbd5e1;border-radius:6px;box-sizing:border-box">
                {{range .LocalModels}}
                <option value="{{.ID}}" data-url="{{.BaseURL}}" data-ocr="{{if .IsOCR}}1{{else}}0{{end}}">{{.ID}} ({{.Source}}{{if .Live}} — активна{{end}})</option>
                {{else}}
                <option value="">— укажите модель вручную или обновите список —</option>
                {{end}}
              </select>
              <button type="button" class="btn" id="ob-an-refresh" title="{{t $.Lang "Обновить список локальных моделей"}}">{{t $.Lang "Обновить"}}</button>
            </div>
          </div>
          <div style="display:grid;grid-template-columns:1fr 1fr;gap:8px">
            <div>
              <label style="display:block;color:#475569;margin-bottom:3px">{{t $.Lang "Или имя модели вручную"}}</label>
              <input type="text" id="ob-an-local-custom" placeholder="lfm3-1.7b-looped" style="width:100%;padding:6px 8px;border:1px solid #cbd5e1;border-radius:6px;box-sizing:border-box">
            </div>
            <div>
              <label style="display:block;color:#475569;margin-bottom:3px">{{t $.Lang "Локальный URL"}}</label>
              <input type="text" id="ob-an-local-url" value="http://127.0.0.1:1234/v1" style="width:100%;padding:6px 8px;border:1px solid #cbd5e1;border-radius:6px;box-sizing:border-box">
            </div>
          </div>
        </div>

        <div id="ob-an-api-box" style="display:none;flex-direction:column;gap:8px;font-size:13px">
          <div>
            <label style="display:block;color:#475569;margin-bottom:3px">{{t $.Lang "Провайдер API"}}</label>
            <select id="ob-an-api-provider" style="width:100%;padding:6px 8px;border:1px solid #cbd5e1;border-radius:6px;box-sizing:border-box">
              <option value="openai">OpenAI</option>
              <option value="gemini">Google Gemini</option>
              <option value="anthropic">Anthropic</option>
              <option value="compatible">OpenAI-совместимый API</option>
            </select>
          </div>
          <div>
            <label style="display:block;color:#475569;margin-bottom:3px">{{t $.Lang "API-ключ"}}</label>
            <input type="password" id="ob-an-api-key" autocomplete="off" placeholder="sk-..." style="width:100%;padding:6px 8px;border:1px solid #cbd5e1;border-radius:6px;box-sizing:border-box">
          </div>
          <div style="display:grid;grid-template-columns:1fr 1fr;gap:8px">
            <div>
              <label style="display:block;color:#475569;margin-bottom:3px">{{t $.Lang "Модель"}}</label>
              <input type="text" id="ob-an-api-model" placeholder="gpt-4o-mini" style="width:100%;padding:6px 8px;border:1px solid #cbd5e1;border-radius:6px;box-sizing:border-box">
            </div>
            <div>
              <label style="display:block;color:#475569;margin-bottom:3px">{{t $.Lang "Base URL (необязательно)"}}</label>
              <input type="text" id="ob-an-api-url" placeholder="https://api.openai.com/v1" style="width:100%;padding:6px 8px;border:1px solid #cbd5e1;border-radius:6px;box-sizing:border-box">
            </div>
          </div>
        </div>
        {{end}}
      </div>
    </div>

    {{if and .CanCreateDraft .DocumentEntities}}
    <!-- Раздел 3: Сценарий документа в базе -->
    <div style="border:1px solid #cbd5e1;border-radius:8px;padding:12px;background:#f8fafc">
      <div style="font-weight:700;font-size:14px;color:#0f172a;margin-bottom:8px">{{t $.Lang "3. Сценарий документа в базе (вид документа)"}}</div>
      <div style="display:flex;gap:16px;flex-wrap:wrap;align-items:center;font-size:13px;margin-bottom:8px">
        <label style="cursor:pointer"><input type="radio" name="entity_mode" value="algo" checked> {{t $.Lang "По алгоритму (автоматически)"}}</label>
        <label style="cursor:pointer"><input type="radio" name="entity_mode" value="ai"> {{t $.Lang "Через ИИ"}}</label>
        <label style="cursor:pointer"><input type="radio" name="entity_mode" value="manual"> {{t $.Lang "Вручную"}}</label>
      </div>
      <div id="ob-entity-manual-box" style="display:none;margin-bottom:8px;font-size:13px">
        <label style="color:#475569;margin-right:8px">{{t $.Lang "Вид документа по умолчанию:"}}</label>
        <select id="ob-ocr-manual-entity" style="padding:6px 8px;border:1px solid #cbd5e1;border-radius:6px">
          {{range .DocumentEntities}}
          <option value="{{.}}">{{.}}</option>
          {{end}}
        </select>
      </div>
      <div style="display:flex;gap:18px;flex-wrap:wrap;font-size:13px;color:#334155">
        <label style="cursor:pointer"><input type="checkbox" id="ob-ocr-auto-draft"> {{t $.Lang "Автоматически создавать документы в базе после распознавания"}}</label>
        <label style="cursor:pointer"><input type="checkbox" id="ob-ocr-auto-post" checked> {{t $.Lang "Проводить документы автоматически (при отсутствии ошибок сверки)"}}</label>
      </div>
    </div>
    {{end}}

    <div>
      <label style="font-weight:600;display:block;margin-bottom:6px">{{t $.Lang "Файлы документов (любые форматы: изображения, PDF, DOCX, XLSX, CSV, TXT, XML, JSON и др.)"}}</label>
      <input type="file" id="ob-ocr-files" name="file" multiple>
    </div>
    <div style="display:flex;gap:18px;flex-wrap:wrap;align-items:center;font-size:13px;color:#475569">
      <label><input type="checkbox" id="ob-ocr-two-stage" checked> {{t $.Lang "Двухэтапный OCR (спец. OCR → JSON)"}}</label>
      <label><input type="checkbox" id="ob-ocr-verify" checked> {{t $.Lang "Перепроверка OCR при ошибках"}}</label>
      <label><input type="checkbox" id="ob-ocr-force-vision"> {{t $.Lang "Принудительно Vision для PDF"}}</label>
      <label><input type="checkbox" id="ob-ocr-hybrid-pdf"> {{t $.Lang "Гибридный режим (текст PDF + Vision)"}}</label>
    </div>
    <div style="display:flex;gap:10px;flex-wrap:wrap;align-items:center">
      <button type="submit" class="btn btn-primary" id="ob-ocr-run">{{t $.Lang "Распознать"}}</button>
      <button type="button" class="btn" id="ob-ocr-xlsx" disabled>{{t $.Lang "Скачать Excel (.xlsx)"}}</button>
      <button type="button" class="btn" id="ob-ocr-json" disabled>{{t $.Lang "Скачать JSON (.json)"}}</button>
      <span id="ob-ocr-status" style="font-size:13px;color:#475569"></span>
    </div>
  </form>
</div>

<div id="ob-ocr-results" style="margin-top:16px;display:flex;flex-direction:column;gap:16px"></div>

<script>
(function(){
  var form = document.getElementById('ob-ocr-form');
  var filesInput = document.getElementById('ob-ocr-files');
  var runBtn = document.getElementById('ob-ocr-run');
  var xlsxBtn = document.getElementById('ob-ocr-xlsx');
  var jsonBtn = document.getElementById('ob-ocr-json');
  var statusEl = document.getElementById('ob-ocr-status');
  var resultsEl = document.getElementById('ob-ocr-results');
  var isAdmin = {{if .IsAdmin}}true{{else}}false{{end}};
  var canCreateDraft = {{if .CanCreateDraft}}true{{else}}false{{end}};
  var docEntities = [{{range $i, $e := .DocumentEntities}}{{if $i}},{{end}}"{{js $e}}"{{end}}];
  var lastBatch = null;

  function selectedMode(name) {
    var el = form.querySelector('input[name="' + name + '"]:checked');
    return el ? el.value : 'local';
  }

  function syncModeBoxes() {
    if (isAdmin) {
      var ocrMode = selectedMode('ocr_mode');
      var ocrLocalBox = document.getElementById('ob-ocr-local-box');
      var ocrApiBox = document.getElementById('ob-ocr-api-box');
      if (ocrLocalBox) ocrLocalBox.style.display = ocrMode === 'local' ? 'flex' : 'none';
      if (ocrApiBox) ocrApiBox.style.display = ocrMode === 'api' ? 'flex' : 'none';
    }

    var anMode = selectedMode('analysis_mode');
    var anAlgoBox = document.getElementById('ob-an-algo-box');
    var anLocalBox = document.getElementById('ob-an-local-box');
    var anApiBox = document.getElementById('ob-an-api-box');
    if (anAlgoBox) anAlgoBox.style.display = anMode === 'algo' ? 'flex' : 'none';
    if (anLocalBox) anLocalBox.style.display = anMode === 'local' ? 'flex' : 'none';
    if (anApiBox) anApiBox.style.display = anMode === 'api' ? 'flex' : 'none';

    var twoStageEl = document.getElementById('ob-ocr-two-stage');
    if (twoStageEl) {
      if (anMode === 'algo') {
        if (!twoStageEl.disabled) {
          twoStageEl.dataset.prevChecked = twoStageEl.checked ? '1' : '0';
        }
        twoStageEl.checked = false;
        twoStageEl.disabled = true;
      } else {
        if (twoStageEl.disabled && twoStageEl.dataset.prevChecked !== undefined) {
          twoStageEl.checked = twoStageEl.dataset.prevChecked === '1';
        }
        twoStageEl.disabled = false;
      }
    }

    var manualEntityBox = document.getElementById('ob-entity-manual-box');
    if (manualEntityBox) {
      manualEntityBox.style.display = selectedMode('entity_mode') === 'manual' ? 'block' : 'none';
    }
  }

  form.querySelectorAll('input[name="ocr_mode"], input[name="analysis_mode"], input[name="entity_mode"]').forEach(function(r){
    r.addEventListener('change', syncModeBoxes);
  });
  syncModeBoxes();

  var refreshBtn = document.getElementById('ob-an-refresh');
  function parseJSONResponse(r) {
    return r.text().then(function(txt){
      var parsed = null;
      try { parsed = txt ? JSON.parse(txt) : null; } catch (_) {}
      if (!r.ok) {
        var msg = (parsed && parsed.error) ? parsed.error : (txt && txt.trim().slice(0, 200)) || ('HTTP ' + r.status);
        throw new Error(msg);
      }
      if (!parsed) {
        throw new Error('Сервер вернул некорректный ответ (не JSON)');
      }
      return parsed;
    });
  }

  function renderLocalModelsPanel(list) {
    var rowsEl = document.getElementById('ob-local-models-rows');
    if (!rowsEl) return;
    var managed = (list || []).filter(function(m){ return m.managed || m.live; });
    if (!managed.length) {
      rowsEl.innerHTML = '<span style="color:#64748b;font-size:12.5px">Управляемые локальные модели не найдены</span>';
      return;
    }
    rowsEl.innerHTML = managed.map(function(m){
      var roleTag = m.is_ocr ? 'OCR' : 'Анализ / Чат';
      var badge = m.live
        ? '<span style="background:#dcfce7;color:#166534;padding:2px 8px;border-radius:99px;font-size:11.5px;font-weight:600">Запущена</span>'
        : '<span style="background:#e2e8f0;color:#475569;padding:2px 8px;border-radius:99px;font-size:11.5px;font-weight:600">Выгружена</span>';
      var btn = m.managed
        ? (m.live
            ? '<button type="button" class="btn ob-lm-ctl" data-action="stop" data-model="' + esc(m.id) + '" style="padding:4px 10px;font-size:12px">⏹ Остановить</button>'
            : '<button type="button" class="btn btn-primary ob-lm-ctl" data-action="start" data-model="' + esc(m.id) + '" style="padding:4px 10px;font-size:12px">▶ Запустить</button>')
        : '';
      return '<div style="display:flex;align-items:center;gap:8px;padding:6px 10px;background:#fff;border:1px solid #cbd5e1;border-radius:6px">' +
        '<b>' + esc(m.id) + '</b>' +
        '<span style="color:#64748b;font-size:11.5px">[' + esc(roleTag) + ']</span>' +
        badge + btn +
        '</div>';
    }).join('');
  }

  function controlLocalModel(action, modelId) {
    var msgEl = document.getElementById('ob-lm-status-msg');
    var panel = document.getElementById('ob-local-models-panel');
    var btns = panel ? panel.querySelectorAll('button') : [];
    btns.forEach(function(b){ b.disabled = true; });
    if (msgEl) {
      msgEl.style.color = '#475569';
      msgEl.textContent = action === 'start' ? ('Запуск ' + modelId + '...') : 'Выгрузка модели...';
    }
    fetch('/ui/ocr/local-models/control', {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ action: action, model: modelId || '' })
    }).then(parseJSONResponse).then(function(d){
      btns.forEach(function(b){ b.disabled = false; });
      if (msgEl) {
        msgEl.style.color = '#166534';
        msgEl.textContent = 'Готово';
      }
      applyDiscoveredModels((d && d.models) || []);
    }).catch(function(err){
      btns.forEach(function(b){ b.disabled = false; });
      if (msgEl) {
        msgEl.style.color = '#991b1b';
        msgEl.textContent = 'Ошибка: ' + err.message;
      }
    });
  }

  var lmPanel = document.getElementById('ob-local-models-panel');
  if (lmPanel) {
    lmPanel.addEventListener('click', function(ev){
      var btn = ev.target && ev.target.closest ? ev.target.closest('.ob-lm-ctl') : null;
      if (!btn) return;
      controlLocalModel(btn.getAttribute('data-action'), btn.getAttribute('data-model'));
    });
    var lmStopAll = document.getElementById('ob-lm-stop-all');
    if (lmStopAll) {
      lmStopAll.addEventListener('click', function(){ controlLocalModel('stop_all', ''); });
    }
    var lmRefresh = document.getElementById('ob-lm-refresh');
    if (lmRefresh) {
      lmRefresh.addEventListener('click', function(){
        lmRefresh.disabled = true;
        fetch('/ui/ocr/local-models').then(parseJSONResponse).then(function(d){
          lmRefresh.disabled = false;
          applyDiscoveredModels((d && d.models) || []);
        }).catch(function(){ lmRefresh.disabled = false; });
      });
    }
  }

  function applyDiscoveredModels(list) {
    renderLocalModelsPanel(list);
    var anSel = document.getElementById('ob-an-local-select');
    var anUrl = document.getElementById('ob-an-local-url');
    var ocrModel = document.getElementById('ob-ocr-local-model');
    var ocrUrl = document.getElementById('ob-ocr-local-url');
    if (anSel && list && list.length) {
      var prev = anSel.value;
      anSel.innerHTML = list.map(function(m){
        var stateLabel = m.live ? ' — активна' : (m.managed ? ' — автозапуск по очереди' : '');
        var label = m.id + ' (' + (m.source || 'локально') + stateLabel + ')';
        return '<option value="' + esc(m.id) + '" data-url="' + esc(m.base_url || '') + '" data-ocr="' + (m.is_ocr ? '1' : '0') + '">' + esc(label) + '</option>';
      }).join('');
      if (prev && Array.prototype.some.call(anSel.options, function(o){ return o.value === prev; })) {
        anSel.value = prev;
      } else {
        var bestAn = list.find(function(m){ return (m.live || m.managed) && !m.is_ocr; }) || list[0];
        if (bestAn) anSel.value = bestAn.id;
      }
    }
    if (anSel && anUrl) {
      var opt = anSel.options[anSel.selectedIndex];
      var u = opt && opt.getAttribute('data-url');
      if (u) anUrl.value = u;
    }
    if (ocrModel && ocrUrl && list && list.length) {
      var bestOCR = list.find(function(m){ return (m.live || m.managed) && m.is_ocr && m.id.toLowerCase().indexOf('paddle') >= 0; }) ||
                    list.find(function(m){ return (m.live || m.managed) && m.is_ocr; });
      if (bestOCR) {
        ocrModel.value = bestOCR.id;
        if (bestOCR.base_url) ocrUrl.value = bestOCR.base_url;
      }
    }
  }

  var anSelectEl = document.getElementById('ob-an-local-select');
  if (anSelectEl) {
    anSelectEl.addEventListener('change', function(){
      var opt = anSelectEl.options[anSelectEl.selectedIndex];
      var u = opt && opt.getAttribute('data-url');
      var anUrl = document.getElementById('ob-an-local-url');
      if (u && anUrl) anUrl.value = u;
    });
    var initOpt = anSelectEl.options[anSelectEl.selectedIndex];
    var initUrl = initOpt && initOpt.getAttribute('data-url');
    var anUrlInit = document.getElementById('ob-an-local-url');
    if (initUrl && anUrlInit) anUrlInit.value = initUrl;
  }

  if (refreshBtn) {
    refreshBtn.addEventListener('click', function(){
      refreshBtn.disabled = true;
      fetch('/ui/ocr/local-models')
        .then(parseJSONResponse)
        .then(function(d){
          refreshBtn.disabled = false;
          applyDiscoveredModels((d && d.models) || []);
        })
        .catch(function(){ refreshBtn.disabled = false; });
    });
  }
  if (isAdmin) {
    fetch('/ui/ocr/local-models').then(parseJSONResponse).then(function(d){
      applyDiscoveredModels((d && d.models) || []);
    }).catch(function(){});
  }

  function esc(s) {
    if (s === null || s === undefined) return '';
    return String(s).replace(/&/g,'&amp;').replace(/</g,'&lt;').replace(/>/g,'&gt;').replace(/"/g,'&quot;');
  }

  function statusBadge(st) {
    if (st === 'ok') return '<span style="background:#dcfce7;color:#166534;padding:2px 8px;border-radius:99px;font-size:12px;font-weight:600">OK</span>';
    if (st === 'warnings') return '<span style="background:#fef3c7;color:#92400e;padding:2px 8px;border-radius:99px;font-size:12px;font-weight:600">' + esc('Требует проверки') + '</span>';
    return '<span style="background:#fde8e8;color:#991b1b;padding:2px 8px;border-radius:99px;font-size:12px;font-weight:600">' + esc('Ошибки сверки') + '</span>';
  }

  function fieldOrigin(origins, field) {
    return (origins && origins[field]) || '';
  }

  function numInputValue(val, orig) {
    if (orig === 'missing') return '';
    if (val === null || val === undefined || val === '') return '0';
    return String(val);
  }

  function numInputAttrs(orig, baseStyle) {
    var st = baseStyle || '';
    var ph = '';
    var title = '';
    if (orig === 'missing') {
      st += ';border-color:#f59e0b;background:#fffbeb';
      ph = ' placeholder="Не распознано"';
      title = ' title="Не распознано в документе"';
    } else if (orig === 'computed') {
      st += ';border-color:#60a5fa;background:#eff6ff';
      title = ' title="Вычислено автоматически"';
    }
    return { style: st, ph: ph, title: title };
  }

  function numLabelSuffix(orig) {
    if (orig === 'missing') return ' <span style="color:#b45309;font-size:11px">(не распознано)</span>';
    if (orig === 'computed') return ' <span style="color:#1d4ed8;font-size:11px">(вычислено)</span>';
    return '';
  }

  function renderBatch(batch) {
    resultsEl.innerHTML = '';
    if (batch.errors && batch.errors.length) {
      var errCard = document.createElement('div');
      errCard.className = 'card';
      errCard.style.borderLeft = '4px solid #dc2626';
      errCard.innerHTML = '<div style="font-weight:600;color:#991b1b;margin-bottom:6px">Ошибки чтения файлов</div>' +
        batch.errors.map(function(e){ return '<div style="font-size:13px"><b>' + esc(e.file) + ':</b> ' + esc(e.error) + '</div>'; }).join('');
      resultsEl.appendChild(errCard);
    }

    if (canCreateDraft && docEntities.length && batch.documents && batch.documents.length) {
      var bar = document.createElement('div');
      bar.className = 'card';
      bar.style.display = 'flex';
      bar.style.justifyContent = 'space-between';
      bar.style.alignItems = 'center';
      bar.style.flexWrap = 'wrap';
      bar.style.gap = '10px';
      bar.style.background = '#f0fdf4';
      bar.style.borderColor = '#bbf7d0';
      bar.innerHTML = '<div style="font-size:13px;color:#166534"><b>Пакетный перенос в базу:</b> документы создаются последовательно по цепочке (Счёт → Приход → Расход) с автосозданием НСИ и связью оснований.</div>' +
        '<div style="display:flex;gap:10px;align-items:center">' +
        '<button type="button" class="btn btn-primary" id="ob-ocr-batch-import">Перенести все в базу (' + batch.documents.length + ')</button>' +
        '<span id="ob-ocr-batch-status" style="font-size:13px"></span></div>';
      resultsEl.appendChild(bar);
    }

    (batch.documents || []).forEach(function(doc, idx){
      var h = doc.header || {};
      var seller = h.seller || {};
      var buyer = h.buyer || {};
      var totals = h.totals || {};
      var card = document.createElement('div');
      card.className = 'card';

      var vInfo = '';
      if (doc.quality && doc.quality.verify && doc.quality.verify.checked) {
        var v = doc.quality.verify;
        vInfo = v.improved ? ' · перепроверено OCR' : (v.ungrounded_fields ? ' · неподтв.: ' + v.ungrounded_fields : ' · подтверждено текстом');
      }
      var html = '<div style="display:flex;justify-content:space-between;align-items:center;gap:10px;flex-wrap:wrap;margin-bottom:10px">' +
        '<div><b>' + esc(h.doc_type || 'Документ') + ' №' + esc(h.number || '—') + ' от ' + esc(h.date || '—') + '</b> ' +
        '<span style="color:#64748b;font-size:12px">(' + esc(doc.quality && doc.quality.source_file) + ', ' + esc(doc.quality && doc.quality.mode) + esc(vInfo) + ')</span></div>' +
        '<div>' + statusBadge(doc.validation_status) + '</div>' +
        '</div>';

      var tOrigNoVAT = fieldOrigin(totals.field_origins, 'amount_without_vat');
      var tOrigVAT = fieldOrigin(totals.field_origins, 'vat_amount');
      var tOrigTotal = fieldOrigin(totals.field_origins, 'total_with_vat');
      var tAttrNoVAT = numInputAttrs(tOrigNoVAT, 'width:100%;padding:4px 6px;border:1px solid #cbd5e1;border-radius:4px;box-sizing:border-box;text-align:right');
      var tAttrVAT = numInputAttrs(tOrigVAT, 'width:100%;padding:4px 6px;border:1px solid #cbd5e1;border-radius:4px;box-sizing:border-box;text-align:right');
      var tAttrTotal = numInputAttrs(tOrigTotal, 'width:100%;padding:4px 6px;border:1px solid #cbd5e1;border-radius:4px;box-sizing:border-box;text-align:right;font-weight:700');

      html += '<div style="display:grid;grid-template-columns:repeat(auto-fit,minmax(220px,1fr));gap:8px;font-size:12.5px;margin-bottom:12px">' +
        '<div><label style="color:#64748b;display:block">Номер</label><input class="ob-edit-hdr" data-idx="' + idx + '" data-path="number" value="' + esc(h.number || '') + '" style="width:100%;padding:4px 6px;border:1px solid #cbd5e1;border-radius:4px;box-sizing:border-box"></div>' +
        '<div><label style="color:#64748b;display:block">Дата (ГГГГ-ММ-ДД)</label><input class="ob-edit-hdr" data-idx="' + idx + '" data-path="date" value="' + esc(h.date || '') + '" style="width:100%;padding:4px 6px;border:1px solid #cbd5e1;border-radius:4px;box-sizing:border-box"></div>' +
        '<div><label style="color:#64748b;display:block">Продавец</label><input class="ob-edit-hdr" data-idx="' + idx + '" data-path="seller.name" value="' + esc(seller.name || '') + '" style="width:100%;padding:4px 6px;border:1px solid #cbd5e1;border-radius:4px;box-sizing:border-box"></div>' +
        '<div><label style="color:#64748b;display:block">ИНН продавца</label><input class="ob-edit-hdr" data-idx="' + idx + '" data-path="seller.inn" value="' + esc(seller.inn || '') + '" style="width:100%;padding:4px 6px;border:1px solid #cbd5e1;border-radius:4px;box-sizing:border-box"></div>' +
        '<div><label style="color:#64748b;display:block">Покупатель</label><input class="ob-edit-hdr" data-idx="' + idx + '" data-path="buyer.name" value="' + esc(buyer.name || '') + '" style="width:100%;padding:4px 6px;border:1px solid #cbd5e1;border-radius:4px;box-sizing:border-box"></div>' +
        '<div><label style="color:#64748b;display:block">ИНН покупателя</label><input class="ob-edit-hdr" data-idx="' + idx + '" data-path="buyer.inn" value="' + esc(buyer.inn || '') + '" style="width:100%;padding:4px 6px;border:1px solid #cbd5e1;border-radius:4px;box-sizing:border-box"></div>' +
        '<div><label style="color:#64748b;display:block">Договор</label><input class="ob-edit-hdr" data-idx="' + idx + '" data-path="contract" value="' + esc(h.contract || '') + '" style="width:100%;padding:4px 6px;border:1px solid #cbd5e1;border-radius:4px;box-sizing:border-box"></div>' +
        '<div><label style="color:#64748b;display:block">Без НДС' + numLabelSuffix(tOrigNoVAT) + '</label><input class="ob-edit-hdr" data-idx="' + idx + '" data-path="totals.amount_without_vat" value="' + esc(numInputValue(totals.amount_without_vat, tOrigNoVAT)) + '"' + tAttrNoVAT.ph + tAttrNoVAT.title + ' style="' + tAttrNoVAT.style + '"></div>' +
        '<div><label style="color:#64748b;display:block">НДС' + numLabelSuffix(tOrigVAT) + '</label><input class="ob-edit-hdr" data-idx="' + idx + '" data-path="totals.vat_amount" value="' + esc(numInputValue(totals.vat_amount, tOrigVAT)) + '"' + tAttrVAT.ph + tAttrVAT.title + ' style="' + tAttrVAT.style + '"></div>' +
        '<div><label style="color:#64748b;display:block">Итого с НДС (' + esc(h.currency || 'RUB') + ')' + numLabelSuffix(tOrigTotal) + '</label><input class="ob-edit-hdr" data-idx="' + idx + '" data-path="totals.total_with_vat" value="' + esc(numInputValue(totals.total_with_vat, tOrigTotal)) + '"' + tAttrTotal.ph + tAttrTotal.title + ' style="' + tAttrTotal.style + '"></div>';
      if (h.doc_type === 'НакладнаяТребование' || h.doc_type === 'РасходнаяНакладная' || h.department || h.mol || h.base_document || h.payment_purpose || h.issued_by) {
        html += '<div><label style="color:#64748b;display:block">Подразделение</label><input class="ob-edit-hdr" data-idx="' + idx + '" data-path="department" value="' + esc(h.department || '') + '" style="width:100%;padding:4px 6px;border:1px solid #cbd5e1;border-radius:4px;box-sizing:border-box"></div>' +
          '<div><label style="color:#64748b;display:block">МОЛ / Получатель</label><input class="ob-edit-hdr" data-idx="' + idx + '" data-path="mol" value="' + esc(h.mol || '') + '" style="width:100%;padding:4px 6px;border:1px solid #cbd5e1;border-radius:4px;box-sizing:border-box"></div>' +
          '<div><label style="color:#64748b;display:block">Телефон</label><input class="ob-edit-hdr" data-idx="' + idx + '" data-path="phone" value="' + esc(h.phone || '') + '" style="width:100%;padding:4px 6px;border:1px solid #cbd5e1;border-radius:4px;box-sizing:border-box"></div>' +
          '<div><label style="color:#64748b;display:block">Назначение (цель)</label><input class="ob-edit-hdr" data-idx="' + idx + '" data-path="payment_purpose" value="' + esc(h.payment_purpose || '') + '" style="width:100%;padding:4px 6px;border:1px solid #cbd5e1;border-radius:4px;box-sizing:border-box"></div>' +
          '<div><label style="color:#64748b;display:block">Документ-основание</label><input class="ob-edit-hdr" data-idx="' + idx + '" data-path="base_document" value="' + esc(h.base_document || '') + '" style="width:100%;padding:4px 6px;border:1px solid #cbd5e1;border-radius:4px;box-sizing:border-box"></div>' +
          '<div><label style="color:#64748b;display:block">Сдал (выдал)</label><input class="ob-edit-hdr" data-idx="' + idx + '" data-path="issued_by" value="' + esc(h.issued_by || '') + '" style="width:100%;padding:4px 6px;border:1px solid #cbd5e1;border-radius:4px;box-sizing:border-box"></div>';
      }
      html += '</div>';

      if (doc.warnings && doc.warnings.length) {
        html += '<div style="background:#fffbeb;border:1px solid #fde68a;border-radius:6px;padding:8px 10px;margin-bottom:12px;font-size:12.5px">' +
          '<b>Замечания сверки:</b><ul style="margin:4px 0 0 18px;padding:0">' +
          doc.warnings.map(function(w){
            var color = w.severity === 'error' ? '#991b1b' : '#92400e';
            return '<li style="color:' + color + '">[' + esc(w.code) + '] ' + esc(w.message) + '</li>';
          }).join('') +
          '</ul></div>';
      }

      if (doc.items && doc.items.length) {
        html += '<div style="overflow-x:auto"><table class="tbl" style="width:100%;font-size:12.5px">' +
          '<thead><tr><th>№</th><th>Наименование</th><th>Ед.</th><th>Кол-во</th><th>Цена</th><th>НДС</th><th>Без НДС</th><th>Сумма НДС</th><th>С НДС</th></tr></thead><tbody>' +
          doc.items.map(function(it, itIdx){
            var hasErr = it.warnings && it.warnings.length;
            var bg = hasErr ? ' style="background:#fef2f2"' : '';
            var inp = 'width:100%;padding:3px 5px;border:1px solid #e2e8f0;border-radius:4px;box-sizing:border-box;font-size:12px';
            var oQty = fieldOrigin(it.field_origins, 'quantity');
            var oPrice = fieldOrigin(it.field_origins, 'price');
            var oNoVAT = fieldOrigin(it.field_origins, 'amount_without_vat');
            var oVAT = fieldOrigin(it.field_origins, 'vat_amount');
            var oWithVAT = fieldOrigin(it.field_origins, 'amount_with_vat');
            var aQty = numInputAttrs(oQty, inp + ';width:78px;text-align:right');
            var aPrice = numInputAttrs(oPrice, inp + ';width:90px;text-align:right');
            var aNoVAT = numInputAttrs(oNoVAT, inp + ';width:96px;text-align:right');
            var aVAT = numInputAttrs(oVAT, inp + ';width:86px;text-align:right');
            var aWithVAT = numInputAttrs(oWithVAT, inp + ';width:96px;text-align:right');
            return '<tr' + bg + '><td>' + esc(it.line_no) + '</td>' +
              '<td><input class="ob-edit-item" data-idx="' + idx + '" data-item="' + itIdx + '" data-col="name" value="' + esc(it.name) + '" style="' + inp + ';min-width:180px"></td>' +
              '<td><input class="ob-edit-item" data-idx="' + idx + '" data-item="' + itIdx + '" data-col="unit" value="' + esc(it.unit) + '" style="' + inp + ';width:56px"></td>' +
              '<td><input class="ob-edit-item" data-idx="' + idx + '" data-item="' + itIdx + '" data-col="quantity" value="' + esc(numInputValue(it.quantity, oQty)) + '"' + aQty.ph + aQty.title + ' style="' + aQty.style + '"></td>' +
              '<td><input class="ob-edit-item" data-idx="' + idx + '" data-item="' + itIdx + '" data-col="price" value="' + esc(numInputValue(it.price, oPrice)) + '"' + aPrice.ph + aPrice.title + ' style="' + aPrice.style + '"></td>' +
              '<td><input class="ob-edit-item" data-idx="' + idx + '" data-item="' + itIdx + '" data-col="vat_rate" value="' + esc(it.vat_rate) + '" style="' + inp + ';width:76px"></td>' +
              '<td><input class="ob-edit-item" data-idx="' + idx + '" data-item="' + itIdx + '" data-col="amount_without_vat" value="' + esc(numInputValue(it.amount_without_vat, oNoVAT)) + '"' + aNoVAT.ph + aNoVAT.title + ' style="' + aNoVAT.style + '"></td>' +
              '<td><input class="ob-edit-item" data-idx="' + idx + '" data-item="' + itIdx + '" data-col="vat_amount" value="' + esc(numInputValue(it.vat_amount, oVAT)) + '"' + aVAT.ph + aVAT.title + ' style="' + aVAT.style + '"></td>' +
              '<td><input class="ob-edit-item" data-idx="' + idx + '" data-item="' + itIdx + '" data-col="amount_with_vat" value="' + esc(numInputValue(it.amount_with_vat, oWithVAT)) + '"' + aWithVAT.ph + aWithVAT.title + ' style="' + aWithVAT.style + '"></td></tr>';
          }).join('') +
          '</tbody></table></div>';
      }

      if (doc.quality && doc.quality.raw_notes) {
        html += '<details style="margin-top:10px;font-size:12px;color:#475569"><summary style="cursor:pointer;font-weight:600">Показать исходный текст (OCR)</summary>' +
          '<pre style="white-space:pre-wrap;background:#f8fafc;border:1px solid #e2e8f0;border-radius:6px;padding:8px;max-height:260px;overflow:auto;margin-top:6px">' +
          esc(doc.quality.raw_notes) + '</pre></details>';
      }

      if (canCreateDraft && docEntities.length) {
        var sug = (batch.suggestions && batch.suggestions[idx]) || null;
        var chosenEntity = (sug && sug.entity) ? sug.entity : docEntities[0];
        var srcLabel = '';
        if (sug && sug.source) {
          var srcName = sug.source === 'ai' ? 'ИИ' : (sug.source === 'manual' ? 'Вручную' : 'Алгоритм');
          srcLabel = '<span style="font-size:12px;color:#475569;background:#f1f5f9;border:1px solid #cbd5e1;border-radius:6px;padding:3px 8px">' +
            esc(srcName + (sug.reason ? ': ' + sug.reason : '')) + '</span>';
        }
        html += '<div style="display:flex;gap:8px;align-items:center;margin-top:12px;flex-wrap:wrap">' +
          '<select class="ob-ocr-entity" data-idx="' + idx + '" style="padding:6px 8px;border:1px solid #cbd5e1;border-radius:6px">' +
          docEntities.map(function(e){
            var selAttr = e === chosenEntity ? ' selected' : '';
            return '<option value="' + esc(e) + '"' + selAttr + '>' + esc(e) + '</option>';
          }).join('') +
          '</select>' +
          srcLabel +
          '<button type="button" class="btn ob-ocr-draft" data-idx="' + idx + '">Создать черновик в базе</button>' +
          '<span class="ob-ocr-draft-res" data-idx="' + idx + '" style="font-size:13px"></span>' +
          '</div>';
      }

      card.innerHTML = html;
      resultsEl.appendChild(card);
    });

    function createDraftForIndex(idx, btn) {
      var sel = resultsEl.querySelector('.ob-ocr-entity[data-idx="' + idx + '"]');
      var out = resultsEl.querySelector('.ob-ocr-draft-res[data-idx="' + idx + '"]');
      var doc = lastBatch && lastBatch.documents && lastBatch.documents[idx];
      var autoPostEl = document.getElementById('ob-ocr-auto-post');
      var shouldPost = !!(autoPostEl && autoPostEl.checked);
      if (!sel || !doc) return Promise.resolve({ ok: false });
      if (btn) btn.disabled = true;
      out.style.color = '#475569';
      out.textContent = shouldPost ? 'Создание и проведение...' : 'Создание...';
      return fetch('/ui/ocr/draft', {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ entity: sel.value, document: doc, post: shouldPost })
      }).then(parseJSONResponse).then(function(d){
        if (btn) btn.disabled = false;
        if (d.error) { out.style.color = '#991b1b'; out.textContent = d.error; return { ok: false, error: d.error }; }
        out.style.color = d.posted ? '#166534' : (d.post_error ? '#92400e' : '#166534');
        var label = d.posted ? 'Создан и проведён: ' : 'Черновик создан: ';
        var msg = label + '<a href="' + esc(d.url) + '">' + esc(d['подпись'] || d.id) + '</a>';
        if (d.post_error) {
          msg += '<div style="color:#92400e;font-size:12px;margin-top:4px">' + esc(d.post_error) + '</div>';
        }
        if (d.warnings && d.warnings.length) {
          msg += '<div style="color:#92400e;font-size:12px;margin-top:4px">' + d.warnings.map(esc).join('<br>') + '</div>';
        }
        out.innerHTML = msg;
        return { ok: true, posted: !!d.posted };
      }).catch(function(e){
        if (btn) btn.disabled = false;
        out.style.color = '#991b1b';
        out.textContent = e.message;
        return { ok: false, error: e.message };
      });
    }

    function docImportPriority(idx) {
      var sel = resultsEl.querySelector('.ob-ocr-entity[data-idx="' + idx + '"]');
      var ent = sel ? String(sel.value || '').toLowerCase() : '';
      if (ent.indexOf('счет') >= 0 || ent.indexOf('заказ') >= 0) return 1;
      if (ent.indexOf('приход') >= 0 || ent.indexOf('поступлен') >= 0 || ent.indexOf('оприход') >= 0) return 2;
      if (ent.indexOf('расход') >= 0 || ent.indexOf('реализ') >= 0 || ent.indexOf('перемещ') >= 0 || ent.indexOf('списан') >= 0) return 3;
      return 4;
    }

    function importAllSequential() {
      var btns = Array.prototype.slice.call(resultsEl.querySelectorAll('.ob-ocr-draft'));
      if (!btns.length) return;
      btns.sort(function(a, b){
        var ia = parseInt(a.getAttribute('data-idx'), 10);
        var ib = parseInt(b.getAttribute('data-idx'), 10);
        var pa = docImportPriority(ia), pb = docImportPriority(ib);
        return pa !== pb ? pa - pb : ia - ib;
      });
      var batchBtn = document.getElementById('ob-ocr-batch-import');
      var batchSt = document.getElementById('ob-ocr-batch-status');
      if (batchBtn) batchBtn.disabled = true;
      var okCount = 0, postedCount = 0, failCount = 0;
      var chain = Promise.resolve();
      btns.forEach(function(btn){
        chain = chain.then(function(){
          var idx = parseInt(btn.getAttribute('data-idx'), 10);
          return createDraftForIndex(idx, btn).then(function(res){
            if (res && res.ok) {
              okCount++;
              if (res.posted) postedCount++;
            } else {
              failCount++;
            }
          });
        });
      });
      chain.then(function(){
        if (batchBtn) batchBtn.disabled = false;
        if (batchSt) {
          batchSt.style.color = failCount ? '#92400e' : '#166534';
          batchSt.textContent = 'Готово: перенесено ' + okCount + (postedCount ? ', проведено ' + postedCount : '') + (failCount ? ', ошибок/дублей ' + failCount : '');
        }
      });
    }

    function cleanNumericInput(raw) {
      var s = String(raw || '').replace(/[\s\u00a0\u202f]+/g, '').replace(',', '.');
      if (!s || isNaN(Number(s))) return { val: '0', missing: true };
      return { val: s, missing: false };
    }

    resultsEl.querySelectorAll('.ob-edit-hdr').forEach(function(inp){
      inp.addEventListener('input', function(){
        var idx = parseInt(inp.getAttribute('data-idx'), 10);
        var path = inp.getAttribute('data-path').split('.');
        var doc = lastBatch && lastBatch.documents && lastBatch.documents[idx];
        if (!doc) return;
        doc.header = doc.header || {};
        if (path.length === 1) {
          doc.header[path[0]] = inp.value;
        } else if (path.length === 2) {
          doc.header[path[0]] = doc.header[path[0]] || {};
          if (path[0] === 'totals') {
            var parsed = cleanNumericInput(inp.value);
            doc.header.totals[path[1]] = parsed.val;
            doc.header.totals.field_origins = doc.header.totals.field_origins || {};
            doc.header.totals.field_origins[path[1]] = parsed.missing ? 'missing' : 'parsed';
          } else {
            doc.header[path[0]][path[1]] = inp.value;
          }
        }
      });
    });

    resultsEl.querySelectorAll('.ob-edit-item').forEach(function(inp){
      inp.addEventListener('input', function(){
        var idx = parseInt(inp.getAttribute('data-idx'), 10);
        var itemIdx = parseInt(inp.getAttribute('data-item'), 10);
        var col = inp.getAttribute('data-col');
        var doc = lastBatch && lastBatch.documents && lastBatch.documents[idx];
        if (!doc || !doc.items || !doc.items[itemIdx]) return;
        var numCols = {quantity:1, price:1, amount_without_vat:1, vat_amount:1, amount_with_vat:1};
        if (numCols[col]) {
          var parsed = cleanNumericInput(inp.value);
          doc.items[itemIdx][col] = parsed.val;
          doc.items[itemIdx].field_origins = doc.items[itemIdx].field_origins || {};
          doc.items[itemIdx].field_origins[col] = parsed.missing ? 'missing' : 'parsed';
        } else {
          doc.items[itemIdx][col] = inp.value;
        }
      });
    });

    resultsEl.querySelectorAll('.ob-ocr-draft').forEach(function(btn){
      btn.addEventListener('click', function(){
        var idx = parseInt(btn.getAttribute('data-idx'), 10);
        createDraftForIndex(idx, btn);
      });
    });

    var batchBtn = document.getElementById('ob-ocr-batch-import');
    if (batchBtn) {
      batchBtn.addEventListener('click', importAllSequential);
    }

    var autoDraftEl = document.getElementById('ob-ocr-auto-draft');
    if (canCreateDraft && autoDraftEl && autoDraftEl.checked) {
      importAllSequential();
    }
  }

  form.addEventListener('submit', function(ev){
    ev.preventDefault();
    if (!filesInput.files || !filesInput.files.length) {
      statusEl.textContent = 'Выберите файлы для распознавания.';
      return;
    }
    var fd = new FormData();
    for (var i = 0; i < filesInput.files.length; i++) {
      fd.append('file', filesInput.files[i]);
    }
    fd.append('ocr_quality', selectedMode('ocr_quality'));
    fd.append('profile', selectedMode('profile') || 'ru');
    if (isAdmin) {
      var ocrMode = selectedMode('ocr_mode');
      var anMode = selectedMode('analysis_mode');
      if (ocrMode === 'api' && !document.getElementById('ob-ocr-api-key').value.trim()) {
        statusEl.textContent = 'Укажите API-ключ для раздела «1. Выписка текста (OCR)».';
        return;
      }
      if (anMode === 'api' && !document.getElementById('ob-an-api-key').value.trim()) {
        statusEl.textContent = 'Укажите API-ключ для раздела «2. Обработка данных».';
        return;
      }
      fd.append('ocr_mode', ocrMode);
      if (ocrMode === 'local') {
        fd.append('ocr_model', document.getElementById('ob-ocr-local-model').value.trim());
        fd.append('ocr_base_url', document.getElementById('ob-ocr-local-url').value.trim());
      } else {
        fd.append('ocr_provider', document.getElementById('ob-ocr-api-provider').value);
        fd.append('ocr_api_key', document.getElementById('ob-ocr-api-key').value.trim());
        fd.append('ocr_model', document.getElementById('ob-ocr-api-model').value.trim());
        fd.append('ocr_base_url', document.getElementById('ob-ocr-api-url').value.trim());
      }
      fd.append('analysis_mode', anMode);
      if (anMode === 'local') {
        var customAn = document.getElementById('ob-an-local-custom').value.trim();
        var selAn = document.getElementById('ob-an-local-select').value;
        fd.append('analysis_model', customAn || selAn);
        fd.append('analysis_base_url', document.getElementById('ob-an-local-url').value.trim());
      } else if (anMode === 'api') {
        fd.append('analysis_provider', document.getElementById('ob-an-api-provider').value);
        fd.append('analysis_api_key', document.getElementById('ob-an-api-key').value.trim());
        fd.append('analysis_model', document.getElementById('ob-an-api-model').value.trim());
        fd.append('analysis_base_url', document.getElementById('ob-an-api-url').value.trim());
      }
    } else {
      var anModeNonAdmin = selectedMode('analysis_mode');
      if (anModeNonAdmin === 'algo') {
        fd.append('analysis_mode', 'algo');
      }
    }

    if (document.getElementById('ob-ocr-two-stage').checked) fd.append('two_stage_ocr', '1');
    if (document.getElementById('ob-ocr-verify').checked) fd.append('verify_ocr', '1');
    if (document.getElementById('ob-ocr-force-vision').checked) fd.append('force_vision', '1');
    if (document.getElementById('ob-ocr-hybrid-pdf').checked) fd.append('hybrid_pdf', '1');

    var entityModeEl = form.querySelector('input[name="entity_mode"]:checked');
    if (entityModeEl) {
      fd.append('entity_mode', entityModeEl.value);
      if (entityModeEl.value === 'manual') {
        var manSel = document.getElementById('ob-ocr-manual-entity');
        if (manSel) fd.append('manual_entity', manSel.value);
      }
    }

    runBtn.disabled = true;
    setExportDisabled(true);
    statusEl.textContent = 'Запуск распознавания...';

    function handleRecognitionDone(data) {
      runBtn.disabled = false;
      if (data.error) {
        statusEl.textContent = data.error;
        return;
      }
      lastBatch = data;
      var count = (data.documents || []).length;
      var msg = 'Распознано документов: ' + count;
      if (data.saved_xlsx_file || data.saved_json_file) {
        var links = [];
        if (data.saved_xlsx_file) links.push('<a href="/ui/ocr/archive/' + encodeURIComponent(data.saved_xlsx_file) + '">Excel</a>');
        if (data.saved_json_file) links.push('<a href="/ui/ocr/archive/' + encodeURIComponent(data.saved_json_file) + '">JSON</a>');
        statusEl.innerHTML = esc(msg) + ' · Архив: ' + links.join(' | ');
      } else {
        statusEl.textContent = msg;
      }
      setExportDisabled(count === 0 && !(data.errors && data.errors.length));
      renderBatch(data);
    }

    fetch('/ui/ocr/jobs', { method: 'POST', body: fd })
      .then(parseJSONResponse)
      .then(function(start){
        if (start.error) {
          runBtn.disabled = false;
          statusEl.textContent = start.error;
          return;
        }
        var jobId = start.job_id;
        function pollJob() {
          fetch('/ui/ocr/jobs/' + encodeURIComponent(jobId))
            .then(parseJSONResponse)
            .then(function(st){
              if (st.status === 'running') {
                var progress = 'Распознавание: ' + (st.completed || 0) + ' из ' + (st.total || 0);
                if (st.current_file) progress += ' (' + st.current_file + ')';
                statusEl.textContent = progress + '...';
                setTimeout(pollJob, 500);
                return;
              }
              if (st.status === 'error' && !st.result) {
                runBtn.disabled = false;
                statusEl.textContent = st.error || 'Ошибка распознавания';
                return;
              }
              handleRecognitionDone(st.result || {});
            })
            .catch(function(err){
              runBtn.disabled = false;
              statusEl.textContent = 'Ошибка: ' + err.message;
            });
        }
        setTimeout(pollJob, 250);
      })
      .catch(function(err){
        runBtn.disabled = false;
        statusEl.textContent = 'Ошибка: ' + err.message;
      });
  });

  function setExportDisabled(disabled) {
    xlsxBtn.disabled = disabled;
    jsonBtn.disabled = disabled;
  }

  function downloadBlob(blob, filename) {
    var url = URL.createObjectURL(blob);
    var a = document.createElement('a');
    a.href = url;
    a.download = filename;
    document.body.appendChild(a);
    a.click();
    a.remove();
    URL.revokeObjectURL(url);
  }

  xlsxBtn.addEventListener('click', function(){
    if (!lastBatch) return;
    fetch('/ui/ocr/export', {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify(lastBatch)
    }).then(function(r){
      if (!r.ok) {
        return r.text().then(function(t){
          var msg = 'HTTP ' + r.status;
          try { var p = JSON.parse(t); if (p && p.error) msg = p.error; } catch (_) { if (t) msg = t.slice(0, 200); }
          throw new Error(msg);
        });
      }
      return r.blob();
    }).then(function(blob){
      downloadBlob(blob, 'ocr_documents.xlsx');
    }).catch(function(err){
      statusEl.textContent = 'Ошибка выгрузки Excel: ' + err.message;
    });
  });

  jsonBtn.addEventListener('click', function(){
    if (!lastBatch) return;
    var blob = new Blob([JSON.stringify(lastBatch, null, 2)], { type: 'application/json;charset=utf-8' });
    downloadBlob(blob, 'ocr_documents.json');
  });
})();
</script>
</main></div></body></html>
{{end}}
`
