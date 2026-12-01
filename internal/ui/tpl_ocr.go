package ui

const tplOCR = `
{{define "page-ocr"}}
{{template "head" .}}{{template "nav" .}}
<main style="max-width:1180px">
<h2>{{t $.Lang "Обработка данных"}}</h2>

<div class="card">
  <form id="ob-ocr-form" style="display:flex;flex-direction:column;gap:14px">
    <div style="display:grid;grid-template-columns:repeat(auto-fit,minmax(320px,1fr));gap:14px">
      <!-- Раздел 1: Выписка текста (OCR) -->
      <div style="border:1px solid #cbd5e1;border-radius:8px;padding:12px;background:#f8fafc">
        <div style="font-weight:700;font-size:14px;color:#0f172a;margin-bottom:8px">{{t $.Lang "1. Выписка текста (OCR)"}}</div>
        {{if $.IsAdmin}}
        <div style="display:flex;gap:16px;margin-bottom:10px;font-size:13px">
          <label style="cursor:pointer"><input type="radio" name="ocr_mode" value="local" checked> {{t $.Lang "Локально (glm-ocr)"}}</label>
          <label style="cursor:pointer"><input type="radio" name="ocr_mode" value="api"> {{t $.Lang "Через API"}}</label>
        </div>

        <div id="ob-ocr-local-box" style="display:flex;flex-direction:column;gap:8px;font-size:13px">
          <div>
            <label style="display:block;color:#475569;margin-bottom:3px">{{t $.Lang "Локальная OCR-модель"}}</label>
            <input type="text" id="ob-ocr-local-model" value="glm-ocr" style="width:100%;padding:6px 8px;border:1px solid #cbd5e1;border-radius:6px;box-sizing:border-box">
          </div>
          <div>
            <label style="display:block;color:#475569;margin-bottom:3px">{{t $.Lang "Локальный URL (LM Studio / Ollama)"}}</label>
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
                <option value="{{.ID}}">{{.ID}} ({{.Source}}{{if .Live}} — активна{{end}})</option>
                {{else}}
                <option value="qwen/qwen3-4b-2507">qwen/qwen3-4b-2507 (локально)</option>
                {{end}}
              </select>
              <button type="button" class="btn" id="ob-an-refresh" title="{{t $.Lang "Обновить список локальных моделей"}}">{{t $.Lang "Обновить"}}</button>
            </div>
          </div>
          <div style="display:grid;grid-template-columns:1fr 1fr;gap:8px">
            <div>
              <label style="display:block;color:#475569;margin-bottom:3px">{{t $.Lang "Или имя модели вручную"}}</label>
              <input type="text" id="ob-an-local-custom" placeholder="qwen/qwen3-4b-2507" style="width:100%;padding:6px 8px;border:1px solid #cbd5e1;border-radius:6px;box-sizing:border-box">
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
      <div style="font-size:13px;color:#334155">
        <label style="cursor:pointer"><input type="checkbox" id="ob-ocr-auto-draft"> {{t $.Lang "Автоматически создавать черновик в базе после распознавания"}}</label>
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
  if (refreshBtn) {
    refreshBtn.addEventListener('click', function(){
      refreshBtn.disabled = true;
      fetch('/ui/ocr/local-models')
        .then(function(r){ return r.json(); })
        .then(function(d){
          refreshBtn.disabled = false;
          var sel = document.getElementById('ob-an-local-select');
          var prev = sel.value;
          var list = (d && d.models) || [];
          if (!list.length) return;
          sel.innerHTML = list.map(function(m){
            var label = m.id + ' (' + (m.source || 'локально') + (m.live ? ' — активна' : '') + ')';
            return '<option value="' + esc(m.id) + '">' + esc(label) + '</option>';
          }).join('');
          if (prev && Array.prototype.some.call(sel.options, function(o){ return o.value === prev; })) {
            sel.value = prev;
          }
        })
        .catch(function(){ refreshBtn.disabled = false; });
    });
  }

  function esc(s) {
    if (s === null || s === undefined) return '';
    return String(s).replace(/&/g,'&amp;').replace(/</g,'&lt;').replace(/>/g,'&gt;').replace(/"/g,'&quot;');
  }

  function statusBadge(st) {
    if (st === 'ok') return '<span style="background:#dcfce7;color:#166534;padding:2px 8px;border-radius:99px;font-size:12px;font-weight:600">OK</span>';
    if (st === 'warnings') return '<span style="background:#fef3c7;color:#92400e;padding:2px 8px;border-radius:99px;font-size:12px;font-weight:600">' + esc('Предупреждения') + '</span>';
    return '<span style="background:#fde8e8;color:#991b1b;padding:2px 8px;border-radius:99px;font-size:12px;font-weight:600">' + esc('Ошибки сверки') + '</span>';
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

      html += '<div style="display:grid;grid-template-columns:repeat(auto-fit,minmax(240px,1fr));gap:10px;font-size:13px;margin-bottom:12px">' +
        '<div><b>Продавец:</b> ' + esc(seller.name) + (seller.inn ? ' (ИНН ' + esc(seller.inn) + ')' : '') + '</div>' +
        '<div><b>Покупатель:</b> ' + esc(buyer.name) + (buyer.inn ? ' (ИНН ' + esc(buyer.inn) + ')' : '') + '</div>' +
        '<div><b>Договор:</b> ' + esc(h.contract || '—') + '</div>' +
        '<div><b>Итого с НДС:</b> <b>' + esc(totals.total_with_vat) + ' ' + esc(h.currency || 'RUB') + '</b> (НДС: ' + esc(totals.vat_amount) + ')</div>' +
        '</div>';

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
          doc.items.map(function(it){
            var hasErr = it.warnings && it.warnings.length;
            var bg = hasErr ? ' style="background:#fef2f2"' : '';
            return '<tr' + bg + '><td>' + esc(it.line_no) + '</td><td>' + esc(it.name) + '</td><td>' + esc(it.unit) + '</td>' +
              '<td style="text-align:right">' + esc(it.quantity) + '</td><td style="text-align:right">' + esc(it.price) + '</td>' +
              '<td>' + esc(it.vat_rate) + '</td><td style="text-align:right">' + esc(it.amount_without_vat) + '</td>' +
              '<td style="text-align:right">' + esc(it.vat_amount) + '</td><td style="text-align:right">' + esc(it.amount_with_vat) + '</td></tr>';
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
      if (!sel || !doc) return;
      if (btn) btn.disabled = true;
      out.style.color = '#475569';
      out.textContent = 'Создание...';
      fetch('/ui/ocr/draft', {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ entity: sel.value, document: doc })
      }).then(function(r){ return r.json(); }).then(function(d){
        if (btn) btn.disabled = false;
        if (d.error) { out.style.color = '#991b1b'; out.textContent = d.error; return; }
        out.style.color = '#166534';
        out.innerHTML = 'Черновик создан: <a href="' + esc(d.url) + '">' + esc(d['подпись'] || d.id) + '</a>';
      }).catch(function(e){
        if (btn) btn.disabled = false;
        out.style.color = '#991b1b';
        out.textContent = e.message;
      });
    }

    resultsEl.querySelectorAll('.ob-ocr-draft').forEach(function(btn){
      btn.addEventListener('click', function(){
        var idx = parseInt(btn.getAttribute('data-idx'), 10);
        createDraftForIndex(idx, btn);
      });
    });

    var autoDraftEl = document.getElementById('ob-ocr-auto-draft');
    if (canCreateDraft && autoDraftEl && autoDraftEl.checked) {
      resultsEl.querySelectorAll('.ob-ocr-draft').forEach(function(btn){
        var idx = parseInt(btn.getAttribute('data-idx'), 10);
        createDraftForIndex(idx, btn);
      });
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
    statusEl.textContent = 'Распознавание...';

    fetch('/ui/ocr/recognize', { method: 'POST', body: fd })
      .then(function(r){ return r.json(); })
      .then(function(data){
        runBtn.disabled = false;
        if (data.error) {
          statusEl.textContent = data.error;
          return;
        }
        lastBatch = data;
        var count = (data.documents || []).length;
        var msg = 'Распознано документов: ' + count;
        if (data.saved_json_path || data.saved_xlsx_path) {
          var saved = [];
          if (data.saved_xlsx_path) saved.push('Excel: ' + data.saved_xlsx_path);
          if (data.saved_json_path) saved.push('JSON: ' + data.saved_json_path);
          msg += ' · Сохранено (' + saved.join(' | ') + ')';
        }
        statusEl.textContent = msg;
        setExportDisabled(count === 0 && !(data.errors && data.errors.length));
        renderBatch(data);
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
      if (!r.ok) throw new Error('HTTP ' + r.status);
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
