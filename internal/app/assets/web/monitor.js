import {editorActive, setText, syncValue, syncOptions, syncList} from '/zte-refresh-dom.js';
import {zteFileManager} from '/zte-files.js';

const app = document.getElementById('app');
const zte = document.documentElement.dataset.deviceFirmware === 'zte-u30air';
const nativeFetch = window.fetch.bind(window);
const number = (value, unit, digits = 0) =>
  Number.isFinite(value) ? value.toFixed(digits) + unit : '';
const mib = value => number(Number.isFinite(value) ? value / 1048576 : null, ' MB', 0);
const gib = value => number(Number.isFinite(value) ? value / 1073741824 : null, ' GB', 2);
function dataVolume(mib) {
  if (!Number.isFinite(mib)) return '—';
  if (mib >= 1048576) return number(mib / 1048576, ' TB', 2);
  if (mib >= 1024) return number(mib / 1024, ' GB', 2);
  if (mib > 0 && mib < 1 / 1024) return number(mib * 1048576, ' B');
  if (mib > 0 && mib < 1) return number(mib * 1024, ' KiB', 1);
  return number(mib, ' MB', Number.isInteger(mib) ? 0 : 2);
}
function simRegistration(info = {}) {
  const states = {'0':'未注册','1':'已注册','2':'正在搜网','3':'驻网被拒（CEREG stat=3）','4':'注册状态未知','5':'漫游注册','6':'已注册 · 仅短信','7':'漫游注册 · 仅短信','8':'仅紧急服务','9':'已注册 · CSFB','10':'漫游注册 · CSFB'};
  const state = (info.wwanRegistered || info.registered === true) && info.registration !== '3' ? '已驻网' :
    states[info.registration] || (info.registered === false && !info.registrationError ? '未注册' : '');
  return [state,info.registrationError].filter(Boolean).join(' · ') || '读取中';
}
function registrationDiagnosis(info) {
  return [simRegistration(info), info.lastError && '基带最近错误 '+info.lastError].filter(Boolean).join(' · ');
}
const show = value => value === null || value === undefined || value === '' ? '读取中' : String(value);
const batteryState = {
  Charging: '正在充电', Discharging: '正在放电', 'Not charging': '未充电', Full: '已充满',
};
const batteryHealth = { Good: '正常', Overheat: '过热', Cold: '过冷', Dead: '失效', 'Over voltage': '过压' };
const powerSource = { usb: 'USB', ac: '外接电源 (AC)', wireless: '无线充电', external: '已接入', 'usb-pd': 'USB PD' };
function displayedBatteryState(battery, paused = battery.managedPause) {
  if (battery.present === false) return '未检测到电池';
  if (paused) return '已暂停充电';
  if (battery.powerConnected === false && battery.state === 'Discharging') return '电池供电';
  return batteryState[battery.state] || '状态读取中';
}
let password = '';
let telemetry;
let knownDevices = [];
let clientIPv4;
let panel;
let pollTimer;
let pendingSample;
let rateTimer;
let pendingRate;
let syncQueued = false;
let speedRunning = false;
let speedResult;
let speedNode = 'auto';
let headerStatus;
let powerSavingActive = false;
let headerTimer;
let headerRequest;
const smsChanges = ['/v1/sms/read-all', '/v1/sms/delete-read'];
let smsSourceView = 'all', callSourceView = 'all';
let smsDeviceView = '', callDeviceView = '';
let smsMessages = new Map();
let smsSearch = '';
const pendingReads = new Set();
const draftKey = 'zte-u30air-sms-draft';
const uplinkStatusKey = 'zte-u30air-uplink-status';
let smsSending = false, smsFeedback = '';
const adminStorageKey = 'zte_admin';
const sessionMarker = 'zte-browser-session';
let signingOut = false;
let nativeSave;

function rememberSession() {
  password = sessionMarker;
  try {
    if (sessionStorage.getItem(adminStorageKey) !== sessionMarker) {
      sessionStorage.setItem(adminStorageKey, sessionMarker);
    }
  } catch {}
}

export async function resumeSession(active) {
  try {
    // The server cookie restores the session independently of the renderer's previous marker.
    sessionStorage.removeItem(String.fromCharCode(109, 50, 97) + '_admin');
  } catch {}
  if (active) {
    rememberSession();
    return;
  }
  try {
    sessionStorage.removeItem(adminStorageKey);
    sessionStorage.removeItem(uplinkStatusKey);
  } catch {}
}

function finishSignOut() {
  try {
    sessionStorage.removeItem(adminStorageKey);
    sessionStorage.removeItem(draftKey);
    sessionStorage.removeItem(uplinkStatusKey);
  } catch {}
  reset();
  location.reload();
}

function checkSession(response) {
  const saving = response.headers.get('X-ZTE-Power-Saving');
  if (saving !== null && powerSavingActive !== (saving === 'true')) {
    powerSavingActive = saving === 'true';
    panel?.querySelector('[data-power-saving-card]')?.refreshPowerSaving?.();
  }
  if (password !== sessionMarker || signingOut ||
      response.status !== 401 || response.headers.get('X-ZTE-Session') !== 'expired') return;
  signingOut = true;
  finishSignOut();
}

async function signOut(button) {
  if (signingOut) return;
  signingOut = true;
  button.disabled = true;
  try {
    const response = await nativeFetch('/v1/logout', {
      method: 'POST', signal: AbortSignal.timeout(6000),
    });
    if (!response.ok) throw new Error('退出失败，请重试');
    finishSignOut();
  } catch (error) {
    signingOut = false;
    button.disabled = false;
    const notice = document.createElement('div');
    notice.id = 'notice';
    notice.className = 'notice error';
    notice.setAttribute('role', 'alert');
    notice.textContent = error.message || '退出失败，请重试';
    const main = app.querySelector('.zte-console-main');
    main?.querySelector(':scope > #notice')?.remove();
    main?.append(notice);
    setTimeout(() => notice.remove(), 5000);
  }
}

window.fetch = async (input, options) => {
  const url = new URL(typeof input === 'string' || input instanceof URL ? input : input.url, location.href);
  if (url.origin === location.origin && url.pathname === '/v1/tail-net') {
    const body = await new Request(input, options).json().catch(() => null);
    if (password !== sessionMarker && body?.password) password = body.password;
    return new Response('{}', { headers: { 'Content-Type': 'application/json' } });
  }
  const observed = ['/v1/login', '/v1/dashboard', '/v1/wifi', '/v1/status', '/v1/settings', '/v1/test', '/v1/advanced/read', '/v1/devices', '/v1/at', '/v1/sms/list','/v1/sms/preview-read', ...smsChanges];
  const observedRequest = observed.includes(url.pathname);
  const sessionRequest = password === sessionMarker && url.pathname.startsWith('/v1/') &&
    url.pathname !== '/v1/maintenance/upload';
  const nativeWrite = url.origin === location.origin && nativeSave?.path === url.pathname && nativeSave.form.isConnected;
  if (url.origin !== location.origin || (!observedRequest && !sessionRequest && !nativeWrite)) return nativeFetch(input, options);
  let request = new Request(input, options);
  let feedback;
  if (nativeWrite && request.method === 'POST') {
    const {form} = nativeSave;
    nativeSave = undefined;
    feedback = form.querySelector(':scope > .zte-save-feedback');
    if (!feedback) {
      feedback = document.createElement('output');
      feedback.className = 'zte-save-feedback';
      form.append(feedback);
    }
    showSaveResult(feedback, 'pending');
  }
  const body = await request.clone().json().catch(() => null);
  if (body && url.pathname === '/v1/sms/list') {
    body.source = smsSourceView;
    if (smsSourceView==='external') body.device=smsDeviceView;
    if (smsSourceView !== 'all') body.filter = 'all';
    request = new Request(request,{body:JSON.stringify(body)});
  }
  if (body && url.pathname === '/v1/settings' && typeof body.webhook === 'string' &&
      document.querySelector('form[data-submit="save-forward"]')) {
    body.barkURL = body.webhook.trim();
    request = new Request(request, { body: JSON.stringify(body) });
  }
  if (body && url.pathname === '/v1/at') {
    const timeout = app.querySelector('#zte-at-timeout');
    if (timeout) body.timeoutMs = timeout.valueAsNumber;
    const command = body.command?.trim() || '';
    const zteIMEI = /^AT\+SPIMEI=([01]),"([0-9]{15})"$/i.exec(command);
    let confirmation = '';
    if (zteIMEI) {
      confirmation = '确认写入卡槽 ' + (Number(zteIMEI[1]) + 1) + ' 的 IMEI（尾号 ' + zteIMEI[2].slice(-4) + '）？';
    } else if (/^AT\+CMGD=1,4$/i.test(command)) {
      confirmation = '删除所有基带短信？此操作不可撤销。';
    }
    if (confirmation) {
      if (!await confirmAction(confirmation)) {
        return new Response('{"error":"已取消操作"}', {status:400,headers:{'Content-Type':'application/json'}});
      }
      body.confirmed = true;
    }
    request = new Request(request, { body: JSON.stringify(body) });
  }
  if (sessionRequest && body && request.method === 'POST' && url.pathname !== '/v1/login') {
    body.password = sessionMarker;
    request = new Request(request, { credentials: 'same-origin', body: JSON.stringify(body) });
  }
  let response;
  try {
    response = await nativeFetch(request);
  } catch (error) {
    if (feedback) showSaveResult(feedback, 'error', error);
    throw error;
  }
  checkSession(response);
  if (feedback) {
    const result = await response.clone().json().catch(() => null);
    if (response.ok && result && acceptedWrite(result)) {
      showSaveResult(feedback, 'success', result.message);
    } else {
      showSaveResult(feedback, 'error', result?.error || result?.message || result?.msg || '设备未确认写入');
    }
  }
  if (response.ok && body && observedRequest) {
    if (url.pathname === '/v1/login' && (await response.clone().json()).session) rememberSession();
    if (password !== sessionMarker && typeof body.password === 'string' && body.password) password = body.password;
    if (['/v1/status', '/v1/settings', '/v1/test'].includes(url.pathname)) {
      const data = await response.clone().json();
      if (typeof data.config?.hasSecret === 'boolean') app.querySelector('#zte-notifications')?.refreshArrivalBark?.(data.config.hasSecret);
    }
    if (url.pathname === '/v1/devices') {
      const data = await response.clone().json();
      knownDevices = (data.sta_online || []).map(device => ({...device, reservationsStatus:data.reservationsStatus,
        reservationsReady:data.reservationsReady}));
      clientIPv4 = data.staticIPv4;
    }
    if (url.pathname === '/v1/wifi' && !zte) void app.querySelector('#zte-wifi-qr')?.refreshQR();
    if (url.pathname === '/v1/sms/list' && body.source === smsSourceView && (body.source!=='external' || body.device===smsDeviceView)) rememberSMSMessages((await response.clone().json()).records, body);
    if (smsChanges.includes(url.pathname)) queueHeader(0);
    scheduleSync();
  }
  return response;
};

function reset() {
  password = '';
  telemetry = undefined;
  knownDevices = [];
  clientIPv4 = undefined;
  smsMessages.clear();
  smsSearch = '';
  headerStatus = undefined;
  clearTimeout(headerTimer);
  headerTimer = undefined;
  headerRequest?.abort();
  renderHeader();
  setSampling();
}

function renderHeader() {
  const battery = app.querySelector('#header-battery');
  const shell = battery?.querySelector('.battery-svg');
  if (shell) {
    battery.dataset.jump = 'battery';
    battery.setAttribute('role', 'button');
    battery.tabIndex = 0;
    let percent = shell.querySelector('.zte-battery-percent');
    if (!percent) {
      shell.setAttribute('viewBox', '0 0 24 24');
      for (const [selector, bounds] of [
        ['.battery-shell', {x:1, y:5, width:20, height:14, rx:3.2}],
        ['.battery-cap', {x:22, y:9, width:2, height:6, rx:1}],
      ]) {
        const rect = shell.querySelector(selector);
        for (const [name, value] of Object.entries(bounds)) rect.setAttribute(name, value);
      }
      percent = document.createElementNS('http://www.w3.org/2000/svg', 'text');
      percent.classList.add('zte-battery-percent');
      percent.setAttribute('x', '11');
      percent.setAttribute('y', '12');
      percent.setAttribute('text-anchor', 'middle');
      percent.setAttribute('dominant-baseline', 'central');
      percent.setAttribute('lengthAdjust', 'spacingAndGlyphs');
      shell.append(percent);
      shell.classList.add('zte-percent-ready');
    }
    const sample = headerStatus?.percent;
    const native = shell.querySelector('#battery-number')?.textContent.trim();
    const sampled = headerStatus && Object.hasOwn(headerStatus, 'percent');
    const level = sampled ? Number.isFinite(sample) ? sample : null :
      /^\d{1,3}$/.test(native || '') ? Number(native) : null;
    const text = level != null && level >= 0 && level <= 100 ? level + '%' : '—';
    if (percent.textContent !== text) {
      percent.textContent = text;
      if (text.length >= 3) percent.setAttribute('textLength', '18');
      else percent.removeAttribute('textLength');
    }
    battery.dataset.batteryLevel = batteryLevel(level);
    if (headerStatus && Object.hasOwn(headerStatus, 'batteryState')) {
      battery.classList.toggle('charging', headerStatus.batteryState === 'Charging');
    }
    battery.setAttribute('aria-label', (text === '—' ? '电池电量读取中' : '电池电量 ' + text) + '，打开电池管理');
  }
  const inbox = app.querySelector('.header-actions [data-action="nav:sms"]');
  if (inbox) {
    let badge = inbox.querySelector('.zte-unread');
    if (!badge) {
      badge = document.createElement('span');
      badge.className = 'unread-badge zte-unread';
      badge.setAttribute('aria-hidden', 'true');
      inbox.append(badge);
    }
    const unread = headerStatus?.unread;
    const known = Number.isInteger(unread) && unread >= 0;
    badge.hidden = !known || unread === 0;
    const text = known ? String(unread) : '';
    if (badge.textContent !== text) badge.textContent = text;
    inbox.setAttribute('aria-label', known ? '短信收件箱 · ' + unread + ' 条未读' : '短信收件箱');
  }
  const unreadCount = app.querySelector('.sms-total > .pill');
  if (unreadCount) unreadCount.hidden = smsSourceView !== 'all';
  if (unreadCount && smsSourceView === 'all' && Number.isInteger(headerStatus?.unread)) {
    const text = headerStatus.unread + ' 条未读';
    if (unreadCount.textContent !== text) unreadCount.textContent = text;
  }
}

function rememberSMSMessages(records, request) {
  if (!Array.isArray(records)) return;
  smsSearch = typeof request.search === 'string' ? request.search : '';
  const next = request.cursor || (request.beforeDate != null && request.beforeId != null) ? new Map(smsMessages) : new Map();
  for (const message of records) {
    if ((message.type !== 1 && message.type !== 2) || !Number.isSafeInteger(message.id) || !Number.isSafeInteger(message.date)) continue;
    const previous = smsMessages.get(message.id);
    const viewed = previous?.date === message.date && previous.viewed === true;
    next.set(message.id, {
      type:message.type, date:message.date, address:typeof message.address === 'string' ? message.address : '',
      body:typeof message.body === 'string' ? message.body : '', delivery:message.delivery, read:viewed || message.read === true, viewed,
      source:message.source,
      device:message.device,
      deviceName:message.deviceName,
    });
  }
  smsMessages = next;
}

function replyToSMS(address, source, device) {
  const compose = app.querySelector('#sms-compose');
  const phone = compose?.querySelector('#sms-compose-phone');
  if (!phone) return;
  const number = address.trim().replace(/[\s()-]/g, '');
  const canReply = /^\+?[0-9]{1,20}$/.test(number);
  compose.open = true;
  phone.value = canReply ? number : '';
  phone.dispatchEvent(new Event('input', {bubbles:true}));
  const line = compose.querySelector('[data-zte-sms-line]');
  if (line) {
    if (source==='external') void line.loadExtensionChoices?.(device || smsDeviceView);
    else {line.value='';syncPickers.get(line)?.();}
  }
  const currentCompose = app.querySelector('#sms-compose');
  if (!currentCompose) return;
  currentCompose.open = true;
  currentCompose.querySelector('.zte-sms-reply-hint')?.remove();
  if (!canReply) {
    const note = document.createElement('p');
    note.className = 'field-note zte-sms-reply-hint';
    note.textContent = '这条短信没有可用的回复号码，请填写收件人。';
    currentCompose.querySelector('#sms-compose-phone')?.closest('.field')?.after(note);
  }
  currentCompose.scrollIntoView({block:'start'});
  currentCompose.querySelector(canReply ? '#sms-compose-text' : '#sms-compose-phone')?.focus({preventScroll:true});
}

function syncSMSCard(details) {
  const disclosureLabel = details.querySelector(':scope > summary .sms-expand')?.firstChild;
  const disclosureText = details.open ? '隐藏全文 ' : '查看全文 ';
  if (disclosureLabel?.nodeType === Node.TEXT_NODE && disclosureLabel.nodeValue !== disclosureText) {
    disclosureLabel.nodeValue = disclosureText;
  }
  const id = Number(details.id.slice('message-'.length));
  const message = smsMessages.get(id);
  if (!message) return;
  const card = details.parentElement;
  const incoming = message.type === 1;
  const unread = incoming && !message.read;
  card.classList.toggle('unread', unread);
  const badge = details.querySelector('.sms-state');
  if (badge) {
    badge.classList.toggle('is-unread', unread);
    const label = incoming ? unread ? '未读' : '已读' :
      ({delivered:'已送达',pending:'待送达',failed:'未送达'})[message.delivery] || '已发送';
    setText(badge, label + ' · ' + communicationSource(message));
  }
  const unreadFilter = app.querySelector('[data-action="sms:filter:unread"][aria-pressed="true"]');
  card.hidden = smsSourceView === 'all' && incoming && !!unreadFilter && message.viewed && !details.open;
  const arrow = details.querySelector(':scope > summary .sms-avatar');
  if (arrow && !arrow.hasAttribute('data-sms-reply')) {
    const button = document.createElement('button');
    button.type = 'button';
    button.className = arrow.className;
    button.dataset.smsReply = '';
    button.setAttribute('aria-label', '回复短信');
    button.title = '回复短信';
    button.addEventListener('click', event => {
      event.preventDefault();
      event.stopPropagation();
      const target = smsMessages.get(id) || message;
      replyToSMS(target.address, target.source, target.device);
    });
    button.append(...arrow.childNodes);
    arrow.replaceWith(button);
  }
  const expanded = details.querySelector('.sms-full');
  if (zte && expanded && !expanded.querySelector('.zte-sms-actions')) {
    const actions = document.createElement('div');
    actions.className = 'advanced-actions zte-sms-actions';
    const copy = actionButton('复制正文');
    const remove = actionButton('删除');
    const feedback = document.createElement('output');
    feedback.setAttribute('aria-live', 'polite');
    copy.addEventListener('click', async () => {
      try {
        await copyConsoleText(message.body,expanded);
        feedback.textContent = '已复制';
      } catch (error) { feedback.textContent = error.message; }
    });
    remove.addEventListener('click', async () => {
      if (!await confirmAction('删除这条短信？')) return;
      remove.disabled = true;
      try {
        const result = await (await post('sms/delete', {id,date:message.date,confirmed:true})).json();
        if (result.deleted !== 1) throw new Error('未确认删除');
        smsMessages.delete(id);
        card.remove();
        refreshSMS();
      } catch (error) {
        feedback.textContent = error.message;
        remove.disabled = false;
      }
    });
    actions.append(copy);
    if (incoming) {
      const unread = actionButton('标为未读');
      unread.addEventListener('click', async () => {
        details.open = false;
        unread.disabled = true;
        try {
          const updated = await (await post('sms/mark-unread', {id,date:message.date})).json();
          if (updated.read !== false) throw new Error('未读状态未更新');
          const current = smsMessages.get(id);
          if (current?.date === message.date) {
            current.read = current.viewed = false;
            syncSMSCard(details);
          }
          queueHeader(0);
        } catch (error) {
          details.open = true;
          feedback.textContent = error.message;
        } finally { unread.disabled = false; }
      });
      actions.append(unread);
    }
    actions.append(remove, feedback);
    expanded.append(actions);
  }
}

function refreshSMS() {
  queueHeader(0);
  if (app.querySelector('#sms-compose')) app.querySelector('.page-heading [data-action="refresh"]')?.click();
}

async function deleteReadSMS(button) {
  if (button.disabled) return;
  const panel = button.closest('.sms-panel');
  if (!panel) return;
  let output = panel.querySelector('.zte-sms-delete-result');
  if (!output) {
    output = document.createElement('output');
    output.className = 'zte-sms-delete-result field-note';
    output.setAttribute('aria-live', 'polite');
    panel.querySelector('.sms-toolbar').after(output);
  }
  const search = smsSearch;
  button.disabled = true;
  setText(output, '正在预览所有设备的已读短信');
  try {
    const {token, count} = await (await post('sms/preview-read', {search})).json();
    if (!panel.isConnected) return;
    if (!count) {
      setText(output, '没有符合条件的已读短信');
      return;
    }
    const confirmed = await confirmAction('永久删除所有设备中本次预览的 ' + count + ' 条已读短信？',
      search ? [['搜索关键词', search]] : []);
    if (!confirmed || !panel.isConnected) {
      setText(output, '');
      return;
    }
    showSaveResult(output, 'pending', '', '删除');
    const result = await (await post('sms/delete-read', {token})).json();
    showSaveResult(output, 'success', '已删除 ' + result.deleted + ' 条已读短信', '删除');
    const filter = panel.querySelector('.sms-filters [aria-pressed="true"]');
    if (filter) filter.click();
    else refreshSMS();
  } catch (error) {
    showSaveResult(output, 'error', error, '删除');
  } finally {
    button.disabled = false;
  }
}

function smsToolLine(page) {
  if (smsSourceView !== 'external') return {source:'internal', device:'', name:'主设备'};
  const button = page.querySelector('.zte-sms-line-controls [aria-pressed="true"]');
  return {source:'external', device:smsDeviceView, name:button?.textContent || '扩展设备'};
}

function mountZTEUSSD(page) {
  const form = page.querySelector('form[data-submit="adv:save:ussd"]');
  if (!form) return;
  const current = smsToolLine(page);
  if (form.setSMSLine) return form.setSMSLine(current);
  const lineLabel = document.createElement('p');
  lineLabel.className = 'field-note';
  const command = document.createElement('input');
  command.type = 'text';
  command.autocomplete = 'off';
  command.maxLength = 32;
  command.required = true;
  command.pattern = '[0-9*#]{1,32}';
  const submit = actionButton('发送');
  submit.type = 'submit';
  const output = document.createElement('output');
  output.style.whiteSpace = 'pre-wrap';
  output.setAttribute('aria-live', 'polite');
  const controls = document.createElement('div');
  controls.className = 'advanced-actions';
  controls.append(submit, output);
  let line, revision = 0, reply = false;
  form.dataset.refreshContent = 'custom';
  form.replaceChildren(lineLabel, field('USSD 指令', command), controls);
  form.setSMSLine = next => {
    setText(lineLabel, '操作设备 · ' + next.name);
    if (line?.source === next.source && line?.device === next.device) return;
    line = next;
    revision++;
    reply = false;
    submit.disabled = false;
    command.value = command.placeholder = '';
    setText(submit, '发送');
    setText(output, '');
  };
  form.setSMSLine(current);
  form.addEventListener('submit', async event => {
    event.preventDefault();
    event.stopImmediatePropagation();
    if (submit.disabled || !command.reportValidity()) return;
    const code = command.value.trim();
    const request = revision;
    const target = line;
    if (!await confirmAction('通过' + target.name + '向运营商发送 USSD？') || request !== revision || !form.isConnected) return;
    submit.disabled = true;
    setText(output, '等待运营商应答');
    try {
      const result = await (await post('sms/ussd',{command:code,reply,source:target.source,device:target.device},34000)).json();
      if (request !== revision || !form.isConnected) return;
      reply = result.reply === true;
      command.value = '';
      command.placeholder = reply ? '输入菜单选项后回复' : '';
      setText(submit, reply ? '回复' : '发送');
      setText(output, result.text);
    } catch (error) {
      if (request !== revision || !form.isConnected) return;
      reply = false;
      command.placeholder = '';
      setText(submit, '发送');
      setText(output, error.message);
    } finally {
      if (request === revision) submit.disabled = false;
    }
  }, true);
}

const smsValidityChoices = {twelve_hours:'12 小时',one_day:'1 天',one_week:'1 周',largest:'63 周（最长）'};

function smsValidityLabel(code) {
  const n = Number(code);
  if (n < 144) return (n + 1) * 5 + ' 分钟';
  if (n < 168) return (12 + (n - 143) / 2) + ' 小时';
  if (n < 197) return (n - 166) + ' 天';
  return (n - 192) + ' 周';
}

function mountZTESMSParameters(page) {
  const form = page.querySelector('form[data-submit="adv:save:sms-settings"]');
  if (!form) return;
  const current = smsToolLine(page);
  if (form.setSMSLine) return form.setSMSLine(current);
  const lineLabel = document.createElement('p');
  lineLabel.className = 'field-note';
  const center = document.createElement('input');
  center.type = 'tel';
  center.maxLength = 24;
  center.autocomplete = 'off';
  const report = document.createElement('input');
  report.type = 'checkbox';
  const validity = indicatorPicker(smsValidityChoices, '基带未返回');
  const fields = document.createElement('fieldset');
  fields.className = 'advanced-fields';
  fields.append(field('短信中心',center), field('有效期',validity.rendered), switchRow('送达报告',report));
  const actions = document.createElement('div');
  actions.className = 'advanced-actions';
  const save = actionButton('保存设置');
  save.type = 'submit';
  const refresh = actionButton('刷新');
  const output = document.createElement('output');
  output.setAttribute('aria-live','polite');
  actions.append(save, refresh, output);
  form.dataset.refreshContent = 'custom';
  form.replaceChildren(lineLabel, fields, actions);
  let line, revision = 0, baseline;
  function render(data) {
    const value = String(data.validity ?? '');
    const options = Object.entries(smsValidityChoices).map(([key, label]) => new Option(label, key));
    if (/^\d{1,3}$/.test(value)) options.push(new Option(smsValidityLabel(value) + '（当前）', value));
    syncOptions(validity.select, options);
    center.value = data.center || '';
    center.disabled = !data.centerKnown && !center.value;
    center.placeholder = center.disabled ? '基带未返回' : '未设置';
    report.disabled = !['0','1'].includes(data.report);
    report.indeterminate = report.disabled;
    report.checked = data.report === '1';
    validity.select.value = value;
    validity.select.disabled = !value;
    syncPickers.get(validity.select)?.();
  }
  async function load(input = {}) {
    const request = ++revision;
    const target = line;
    save.disabled = refresh.disabled = fields.disabled = true;
    if (input.action) showSaveResult(output, 'pending');
    else setText(output, '正在读取基带设置');
    try {
      const data = await (await post('sms/parameters', {...input, source:target.source, device:target.device}, 26000)).json();
      if (request !== revision || !form.isConnected) return;
      baseline = data;
      render(data);
      save.disabled = center.disabled && report.disabled && validity.select.disabled;
      if (input.action) showSaveResult(output, 'success', '短信参数已通过回读');
      else setText(output, save.disabled ? '基带未返回可用的短信参数' :
        (center.disabled || report.disabled || validity.select.disabled) ? '部分参数未从基带读到' : '');
    } catch (error) {
      if (request !== revision || !form.isConnected) return;
      if (input.action) {
        save.disabled = !baseline;
        showSaveResult(output, 'error', error);
      } else {
        baseline = undefined;
        render({});
        setText(output, error.message);
      }
    } finally {
      if (request === revision) refresh.disabled = fields.disabled = false;
    }
  }
  form.setSMSLine = next => {
    setText(lineLabel, '设置设备 · ' + next.name);
    if (line?.source === next.source && line?.device === next.device) return;
    line = next;
    baseline = undefined;
    render({});
    void load();
  };
  form.addEventListener('submit', event => {
    event.preventDefault();
    event.stopImmediatePropagation();
    if (!baseline || save.disabled) return;
    const changes = {};
    if (!center.disabled && center.value !== (baseline.center || '')) changes.center = center.value;
    if (!report.disabled && report.checked !== (baseline.report === '1')) changes.report = report.checked ? '1' : '0';
    if (!validity.select.disabled && validity.select.value !== String(baseline.validity ?? '')) changes.validity = validity.select.value;
    if (Object.keys(changes).length) void load({action:'save', ...changes});
    else setText(output, '设置未更改');
  }, true);
  const read = registerRefresh(form, () => refresh.disabled ? undefined : load());
  refresh.addEventListener('click', read);
  form.setSMSLine(current);
}

function mountZTESMS(page) {
  const form = page.querySelector('form[data-submit="adv:send-sms"]');
  const phone = form?.querySelector('#sms-compose-phone');
  const body = form?.querySelector('#sms-compose-text');
  const send = form?.querySelector('[type="submit"]');
  if (!phone || !body || !send) return;
  const filters = page.querySelector('.sms-filters');
  if (filters) filters.hidden = smsSourceView !== 'all';
  if (form.dataset.zteSend) {
    const output = form.querySelector('[data-zte-sms-result]');
    if (output) {
      if (form.lineControls && !form.lineControls.isConnected) (form.closest('#sms-compose') || form).before(form.lineControls);
      if (output.textContent !== smsFeedback) output.textContent = smsFeedback;
      return;
    }
  }
  form.dataset.zteSend = 'true';
  const source = document.createElement('select');
  source.dataset.zteSmsLine = '';
  const composeChoices=extensionChoices(source);
  source.loadExtensionChoices=preferred=>composeChoices(preferred,true);
  form.prepend(field('发送线路', themedSelect(source, '发送线路')));
  const loadLine = () => composeChoices(smsDeviceView, smsSourceView === 'external');
  const lineTabs = communicationTabs(smsSourceView, smsDeviceView, (nextSource, device) => {
    smsSourceView = nextSource;
    smsDeviceView = device;
    smsMessages.clear();
    const filters = page.querySelector('.sms-filters');
    if (filters) filters.hidden = nextSource !== 'all';
    renderHeader();
    void loadLine();
    mountZTESMSParameters(page);
    mountZTEUSSD(page);
    filters?.querySelector('[data-action="sms:filter:all"]')?.click();
  });
  const lineControls=document.createElement('div');
  lineControls.className='zte-sms-line-controls';
  lineControls.append(lineTabs);
  form.lineControls=lineControls;
  const compose = form.closest('#sms-compose');
  (compose || form).before(lineControls);
  void loadLine();
  const output = document.createElement('output');
  output.dataset.zteSmsResult = '';
  output.setAttribute('aria-live', 'polite');
  output.textContent = smsFeedback;
  const counter = document.createElement('small');
  counter.className = 'field-note';
  const draft = () => {
    if (smsSending) return;
    counter.textContent = body.value.length + ' / 670';
    try { sessionStorage.setItem(draftKey, JSON.stringify({number:phone.value, message:body.value})); } catch {}
  };
  try {
    const saved = JSON.parse(sessionStorage.getItem(draftKey) || '{}');
    if (!phone.value && typeof saved.number === 'string') phone.value = saved.number;
    if (!body.value && typeof saved.message === 'string') body.value = saved.message;
  } catch {}
  phone.maxLength = 40;
  body.maxLength = 670;
  counter.textContent = body.value.length + ' / 670';
  send.disabled = smsSending;
  form.append(counter, output);
  for (const input of [phone, body]) input.addEventListener('input', event => {
    event.stopPropagation();
    if (!smsSending && smsFeedback) output.textContent = smsFeedback = '';
    draft();
  });
  form.addEventListener('submit', async event => {
    event.preventDefault();
    event.stopImmediatePropagation();
    if (smsSending) return;
    if (source.value==='external') {
      setText(output,'请选择一台在线扩展设备');
      return;
    }
    if (!/^\+?\d{1,20}$/.test(phone.value.trim().replace(/[()\s-]/g, '')) || !body.value.trim()) {
      output.textContent = smsFeedback = '请填写有效的收件号码和短信正文';
      return;
    }
    if (!await confirmAction('通过' + (source.value ? '扩展设备' : '内置 SIM') + '发送此短信？可能产生运营商短信费用。')) return;
    smsSending = send.disabled = phone.readOnly = body.readOnly = true;
    output.textContent = smsFeedback = '正在等待发送结果';
    try {
      const result = await (await post('sms/send', {number:phone.value,message:body.value,
        source:source.value?'external':'internal',device:source.value==='external'?'':source.value}, source.value ? 66000 : 60000)).json();
      if (result.state === 'sent') {
        output.textContent = smsFeedback = result.transport === 'wifi'
          ? (result.storagePending ? '运营商已受理，记录待保存' : '运营商已受理 Wi-Fi 短信') :
          result.transport === 'external' ? (result.storagePending ? '外接短信已受理，记录保存失败' : '扩展设备已确认发送') : '基带已确认发送';
        body.value = '';
        counter.textContent = '0 / 670';
        try { sessionStorage.removeItem(draftKey); } catch {}
        refreshSMS();
      } else {
        output.textContent = smsFeedback = '发送结果待确认。请核对已发送列表后再试';
      }
    } catch (error) {
      output.textContent = smsFeedback = error.name === 'TimeoutError' ? '读取发送结果超时，请先核对已发送列表' : error.message;
    } finally {
      smsSending = send.disabled = phone.readOnly = body.readOnly = false;
      const mounted = app.querySelector('form[data-zte-send]');
      if (mounted !== form) {
        mounted?.querySelector('[type="submit"]')?.removeAttribute('disabled');
        if (mounted?.querySelector('#sms-compose-text') && !body.value) mounted.querySelector('#sms-compose-text').value = '';
      }
      scheduleSync();
    }
  }, true);
}

async function markViewedSMS(details) {
  const id = Number(details.id.slice('message-'.length));
  const message = smsMessages.get(id);
  if (!password || message?.type !== 1 || message.read) return;
  const {date} = message;
  const key = id + ':' + date;
  if (pendingReads.has(key)) return;
  pendingReads.add(key);
  details.querySelector('.zte-sms-read-error')?.remove();
  try {
    const result = await (await post('sms/mark-read', {id, date})).json();
    if (result.read !== true) throw new Error('短信已读状态未更新');
    const current = smsMessages.get(id);
    if (current?.date === date) {
      current.read = true;
      current.viewed = true;
      const visible = app.querySelector('.sms-card > details[id="message-' + id + '"]');
      if (visible) syncSMSCard(visible);
    }
    if (Number.isInteger(result.unread) && result.unread >= 0) {
      headerStatus = {...headerStatus, unread:result.unread};
      renderHeader();
    }
    queueHeader(0);
  } catch (error) {
    if (details.isConnected && details.open) {
      const note = document.createElement('p');
      note.className = 'field-note zte-sms-read-error';
      note.setAttribute('role', 'status');
      note.textContent = error.message;
      details.querySelector('.sms-full')?.append(note);
    }
  } finally {
    pendingReads.delete(key);
  }
}

function batteryLevel(level) {
  return !Number.isFinite(level) || level < 0 || level > 100 ? 'unknown'
    : level <= 20 ? 'low' : level <= 40 ? 'medium' : 'high';
}

function usageLevel(percent) {
  return !Number.isFinite(percent) ? 'unknown' : percent >= 90 ? 'high' : percent >= 70 ? 'medium' : 'normal';
}

let bottomNotice;
let connectionNotice;
const bottomNoticeObserver = new MutationObserver(syncBottomNotice);

function currentConnectionNotice() {
  if (bottomNotice?.isConnected && !bottomNotice.hidden && bottomNotice.classList.contains('error') &&
      bottomNotice.textContent.trim() === '暂时无法连接设备，请检查 Wi-Fi 连接后重试。') return bottomNotice;
}

function syncBottomNotice() {
  const notice = app.querySelector('.zte-console-main > #notice');
  if (notice !== bottomNotice) {
    bottomNoticeObserver.disconnect();
    bottomNotice = notice;
    if (notice) bottomNoticeObserver.observe(notice, {childList:true, subtree:true, characterData:true,
      attributes:true, attributeFilter:['hidden', 'class']});
  }
  const active = currentConnectionNotice();
  if (active && active !== connectionNotice && !headerRequest) queueHeader(0);
  connectionNotice = active;
}

function queueHeader(delay = 30000) {
  clearTimeout(headerTimer);
  headerTimer = undefined;
  if (document.hidden) headerRequest?.abort();
  if (!password || document.hidden || !app.querySelector('.header-actions')) return;
  headerTimer = setTimeout(async () => {
    headerTimer = undefined;
    if (headerRequest) {
      queueHeader(1000);
      return;
    }
    const request = new AbortController();
    const notice = currentConnectionNotice();
    headerRequest = request;
    const timeout = setTimeout(() => request.abort(), 6500);
    try {
      const response = await nativeFetch('/v1/header-status', {
        method: 'POST', headers: {'Content-Type': 'application/json'}, body: JSON.stringify({password}), signal: request.signal,
      });
      checkSession(response);
      if (response.ok) {
        const data = await response.json();
        if (!request.signal.aborted) {
          if (notice && notice === currentConnectionNotice()) {
            notice.hidden = true;
            const page = app.querySelector('#page-content');
            if (page) refreshPageData(page, {background:true, header:false});
          }
          headerStatus = data;
          renderHeader();
        }
      }
    } catch {
      // The next visible-page refresh will retry the sample.
    } finally {
      clearTimeout(timeout);
      headerRequest = undefined;
      if (headerTimer === undefined) queueHeader(currentConnectionNotice() ? 3000 : 30000);
    }
  }, delay);
}

const navigationGroups = [
  ['network', '网络连接', ['overview', 'wifi', 'network', 'devices']],
  ['network-tools', '网络工具', []],
  ['network-services', '网络服务', ['tail-net']],
  ['messages', '消息通知', ['sms', 'forward']],
  ['hardware', '设备管理', ['more', 'adbd', 'at']],
];

const modules = {
  battery: {title:'电池管理', label:'电池供电', sidebarLabel:'电池管理', group:'hardware'},
  hardware: {title:'硬件状态', label:'硬件系统', group:'hardware'},
  'zte-extensions': {title:'扩展功能', group:'hardware', icon:'menu-grid', after:'hardware'},
  'external': {title:'扩展设备', group:'hardware', icon:'usb', after:'zte-extensions'},
  indicators: {title:'指示灯', label:'灯光配置', group:'hardware', icon:'indicators', after:'battery'},
  traffic: {title:'流量管理', group:'network', icon:'traffic', page:'network', after:'network'},
  'network-status': {title:zte ? 'SIM 管理' : '网络状态', group:'network', icon:zte ? 'sim' : 'signal', after:'devices'},
  'network-settings': {title:'网络设置', group:'network-tools', icon:'settings', page:'more'},
  hosts: {title:'域名映射', group:'network-tools', icon:'globe'},
  'zte-hotspot-loc': {title:'基站定位', group:'network-tools', icon:'zte-base-loc', after:'hosts'},
  ...(zte ? {'zte-file-sharing': {title:'文件共享', group:'network-services', icon:'storage'}} : {}),
  ssh: {title:'SSH 服务', group:'hardware', icon:'terminal', after:'at'},
  calls: {title:'通话服务', group:'messages', icon:'phone', after:'sms'},
};
const glyphPaths = {
  sim: '<path d="M4.4 5.25h11.7a2 2 0 0 1 1.4.58l3.77 3.77a2 2 0 0 1 .58 1.4v5.6a2.15 2.15 0 0 1-2.15 2.15H4.4a2.15 2.15 0 0 1-2.15-2.15V7.4A2.15 2.15 0 0 1 4.4 5.25Z" fill="currentColor" fill-opacity=".16"/>' +
    '<rect x="6" y="8.5" width="9.6" height="7" rx="1.45" fill="currentColor" fill-opacity=".30" stroke-width="1.25"/>' +
    '<path d="M9.2 8.5v7m3.2-7v7M6 12h9.6" stroke-width="1.1"/>',
  'wifi-calling': '<path d="M13 6a7 7 0 0 1 5 5m-4-8a10 10 0 0 1 7 7M8 5 6 5c-1 0-2 1-2 2 0 7 6 13 13 13 1 0 2-1 2-2v-2l-4-2-2 2c-2-1-4-3-5-5l2-2-2-4Z"/>',
  globe: '<circle cx="12" cy="12" r="9"/><ellipse cx="12" cy="12" rx="4" ry="9"/><path d="M3 12h18"/>',
  battery: '<rect x="3" y="7" width="16" height="10" rx="2"/><path d="M22 10v4M7 12h8"/>',
  hardware: '<rect x="6" y="6" width="12" height="12" rx="2"/><rect x="9" y="9" width="6" height="6" rx="1"/><path d="M9 2v4m6-4v4M9 18v4m6-4v4M2 9h4m-4 6h4m12-6h4m-4 6h4"/>',
  indicators: '<path d="M8.5 17v-1.7a6 6 0 1 1 7 0V17m-7 0h7m-6 3h5M12 1v1M3 6l1.5 1M21 6l-1.5 1M2 12h1.5m17 0H22"/>',
  diagnostics: '<path d="M3 12h4l2-5 4 10 3-5h5"/>',
  'zte-base-loc': '<path d="M6.85 15.95C4.25 16.5 2.8 17.4 2.8 18.45c0 1.55 4.1 2.8 9.2 2.8s9.2-1.25 9.2-2.8c0-1.05-1.45-1.95-4.05-2.5" stroke-width="1.7" opacity=".58"/>' +
    '<path fill="currentColor" stroke="none" fill-rule="evenodd" d="M12 2.35a6.1 6.1 0 0 0-6.1 6.1c0 3.22 3.15 6.54 5.31 8.37a1.22 1.22 0 0 0 1.58 0c2.16-1.83 5.31-5.15 5.31-8.37a6.1 6.1 0 0 0-6.1-6.1Zm0 3.83a2.27 2.27 0 1 1 0 4.54 2.27 2.27 0 0 1 0-4.54Z"/>',
  speed: '<path d="M7 3v16m-4-4 4 4 4-4m6 6V5m-4 4 4-4 4 4"/>',
  storage: '<rect x="3" y="4" width="18" height="16" rx="3"/><path d="M3 14h18m-13 3h.01m3.5 0h.01" stroke-width="2"/>',
  memory: '<rect x="2.5" y="6" width="19" height="10" rx="2"/><path d="M6 16v2m4-2v2m4-2v2m4-2v2M7 9v4m5-4v4m5-4v4"/>',
  radio: '<path d="M8 9a5 5 0 0 0 0 6m8-6a5 5 0 0 1 0 6M4.5 6a9 9 0 0 0 0 12m15-12a9 9 0 0 1 0 12M12 13.7v6.8"/><circle cx="12" cy="12" r="1.8" fill="currentColor" stroke="none"/>',
  traffic: '<path d="M11 3v10h10A9 9 0 1 1 11 3Z"/><path d="M14 3a8 8 0 0 1 7 7h-7Z"/>',
  signal: '<path d="M4 18v2m5-7v7m5-12v12m5-17v17"/>',
  'device-activity': '<path d="M4 8.5h16M4 15.5h16" opacity=".4"/>' +
    '<circle cx="9" cy="8.5" r="3" fill="currentColor" stroke="none"/>' +
    '<circle cx="15" cy="15.5" r="3" fill="currentColor" stroke="none"/>',
  'connection-total': '<path d="M8 8h4a4 4 0 0 1 4 4v4" stroke-width="2.25" opacity=".55"/>' +
    '<rect x="2.5" y="3.5" width="9" height="9" rx="3" fill="currentColor" stroke="none"/>' +
    '<rect x="12.5" y="11.5" width="9" height="9" rx="3" fill="currentColor" stroke="none"/>' +
    '<path d="M5.8 8h2.4m7.6 8h2.4" stroke="white" stroke-width="1.6"/>',
  'connection-tcp': '<rect x="2.5" y="3.5" width="19" height="7.6" rx="3.2" fill="currentColor" stroke="none"/>' +
    '<rect x="2.5" y="12.9" width="19" height="7.6" rx="3.2" fill="currentColor" stroke="none" opacity=".62"/>' +
    '<path d="M7.5 7.3h9m-2-1.9 2 1.9-2 1.9m2 7.5h-9m2-1.9-2 1.9 2 1.9" stroke="white" stroke-width="1.35"/>',
  'connection-udp': '<rect x="2.5" y="3.5" width="19" height="17" rx="4" fill="currentColor" stroke="none"/>' +
    '<path d="M6 10h12m-8-3v3m4-3v3" stroke="white" stroke-width="1.25" opacity=".92"/>' +
    '<rect x="6" y="13" width="12" height="4" rx="1.2" fill="white" stroke="none" opacity=".46"/>',
  'process-count': '<rect x="2.5" y="3.5" width="19" height="17" rx="4" fill="currentColor" stroke="none"/>' +
    '<path d="M10.4 8h6.8m-6.8 4h6.8m-6.8 4h6.8" stroke="white" stroke-width="1.4" opacity=".72"/>' +
    '<circle cx="7" cy="8" r="1" fill="white" stroke="none"/><circle cx="7" cy="12" r="1" fill="white" stroke="none"/>' +
    '<circle cx="7" cy="16" r="1" fill="white" stroke="none"/>',
  clients: '<rect x="3" y="4" width="15" height="11" rx="2"/><path d="M7 19h4"/><rect x="15" y="12" width="6" height="8" rx="1.5" fill="white"/>',
  uptime: '<circle cx="12" cy="12" r="9"/><path d="M12 7v5l3 2"/>',
  wifi: '<path d="M3.5 6.7a12.6 12.6 0 0 1 17 0M7.45 10a6.8 6.8 0 0 1 9.1 0" stroke-width="2.15"/>' +
    '<rect x="2.65" y="13.7" width="18.7" height="7.4" rx="2.55" stroke-width="2"/>' +
    '<circle cx="6.8" cy="17.4" r="1.15" fill="currentColor" stroke="none"/><path d="M11 17.4h5.7" stroke-width="1.7"/>',
  home: '<path d="m3 10 9-7 9 7v9a2 2 0 0 1-2 2H5a2 2 0 0 1-2-2Z"/><path d="M9 21v-7h6v7"/>',
  devices: '<rect x="3" y="4" width="15" height="11" rx="2"/><path d="M7 19h4"/><rect x="15" y="12" width="6" height="8" rx="1.5" fill="white"/>',
  mesh: '<circle cx="12" cy="12" r="2.5"/><circle cx="5" cy="5" r="2"/><circle cx="19" cy="5" r="2"/><circle cx="5" cy="19" r="2"/><circle cx="19" cy="19" r="2"/><path d="m6.5 6.5 3.7 3.7m7.3-3.7-3.7 3.7m-7.3 7.3 3.7-3.7m7.3 3.7-3.7-3.7"/>',
  sms: '<path d="M7 18H5a2 2 0 0 1-2-2V6a2 2 0 0 1 2-2h14a2 2 0 0 1 2 2v10a2 2 0 0 1-2 2h-7l-5 3Z"/><path d="M7 9h10M7 13h7"/>',
  phone: '<path d="M8.4 3.5 10 7.3a1.3 1.3 0 0 1-.4 1.5l-1.5 1.3a12 12 0 0 0 5.8 5.8l1.3-1.5a1.3 1.3 0 0 1 1.5-.4l3.8 1.6a1.5 1.5 0 0 1 .8 1.7l-.6 2.3a1.5 1.5 0 0 1-1.5 1.1A16 16 0 0 1 3.3 4.8a1.5 1.5 0 0 1 1.1-1.5l2.3-.6a1.5 1.5 0 0 1 1.7.8Z"/>',
  send: '<path d="m3 4 18 8-18 8 3-8-3-8Zm3 8h15"/>',
  settings: '<path d="M4 7h7m5 0h4M4 12h3m5 0h8M4 17h9m5 0h2M11 5v4m-4 1v4m6 1v4"/>',
  terminal: '<rect x="3" y="5" width="18" height="14" rx="3"/><path d="m7 9 3 3-3 3m6 0h4"/>',
  usb: '<path d="M12 20V4m-3 3 3-3 3 3M12 15H7V9m5 3h5V7m-2 0h4"/><circle cx="12" cy="20" r="1"/><circle cx="7" cy="8" r="1"/>',
  exit: '<path d="M9 5H5a2 2 0 0 0-2 2v10a2 2 0 0 0 2 2h4m5-11 4 4-4 4m4-4H8"/>',
  eye: '<path d="M3 12s3-6 9-6 9 6 9 6-3 6-9 6-9-6-9-6Z"/><circle cx="12" cy="12" r="2.5"/>',
  'eye-off': '<path d="m4 4 16 16M3 12s3-6 9-6a10 10 0 0 1 9 6 12 12 0 0 1-2.8 3.3M5 9.1 3 12s3 6 9 6c1 0 2-.2 3-.5"/>',
  refresh: '<g stroke-width="1.9"><path d="M20.1 7.9a8.1 8.1 0 0 0-14.25-1.7"/>' +
    '<path class="svg-accent" d="M5.6 3.6v3.15h3.15"/><path d="M3.9 16.1a8.1 8.1 0 0 0 14.25 1.7"/>' +
    '<path class="svg-accent" d="M18.4 20.4v-3.15h-3.15"/></g>',
  power: '<path d="M12 3v9m4.7-5.8a8 8 0 1 1-9.4 0"/>',
  'device-restart': '<path d="M20.1 12A8.1 8.1 0 1 1 17.728 6.272" stroke-width="2.35"/>' +
    '<path fill="currentColor" stroke="none" d="M13.05 6.4 17.55 3a.85.85 0 0 1 1.36.65l.16 5a.85.85 0 0 1-1.1.84l-4.66-1.6a.85.85 0 0 1-.26-1.49Z"/>' +
    '<path d="M7.5 12a4.5 4.5 0 0 0 4.5 4.5" stroke-width="1.7" opacity=".38"/>',
  'device-shutdown': '<path d="M7.239 5.447a8.1 8.1 0 1 0 9.522 0" stroke-width="2.35"/>' +
    '<rect x="10.65" y="2.3" width="2.7" height="9.6" rx="1.35" fill="currentColor" stroke="none"/>' +
    '<path d="M7.75 12.7a4.3 4.3 0 0 0 8.5 0" stroke-width="1.7" opacity=".38"/>',
  'queue-clear': '<path d="M5 7h14M9 7V4h6v3M7 7l1 13h8l1-13m-6 4v5m2-5v5"/>',
  'zte-back': '<path d="M20 12H4m7-7-7 7 7 7" stroke-width="2"/>',
  more: '<circle cx="5" cy="12" r="1"/><circle cx="12" cy="12" r="1"/><circle cx="19" cy="12" r="1"/>',
  'menu-grid': '<rect x="3.7" y="3.7" width="6.4" height="6.4" rx="1.7"/>' +
    '<rect x="14" y="3.7" width="6.4" height="6.4" rx="1.7"/>' +
    '<rect x="3.7" y="14" width="6.4" height="6.4" rx="1.7"/><path d="M17.2 13.9v6.6m-3.3-3.3h6.6"/>',
  chevron: '<path d="m6 9 6 6 6-6"/>',
  unfold: '<path d="m8 9 4-4 4 4m-8 6 4 4 4-4"/>',
  close: '<path d="m7 7 10 10M17 7 7 17"/>',
  down: '<path d="M12 4v16m-6-6 6 6 6-6"/>',
  up: '<path d="M12 20V4m-6 6 6-6 6 6"/>',
  check: '<path d="m5 13 4 4L19 7"/>',
  lock: '<rect x="5" y="10" width="14" height="11" rx="2"/><path d="M8 10V7a4 4 0 1 1 8 0v3"/>',
  search: '<circle cx="10.5" cy="10.5" r="5.5"/><path d="m15 15 4 4"/>',
};

const filledGlyphs = {
  home: '<path fill="currentColor" stroke="none" fill-rule="evenodd" d="M2.8 10 11 3.3a1.6 1.6 0 0 1 2 0l8.2 6.7v8.3a2.7 2.7 0 0 1-2.7 2.7H15v-5.3c0-.8-.6-1.4-1.4-1.4h-3.2c-.8 0-1.4.6-1.4 1.4V21H5.5a2.7 2.7 0 0 1-2.7-2.7Z"/>',
  signal: '<g fill="currentColor" stroke="none"><rect x="3" y="16" width="3" height="5" rx="1.3" opacity=".42"/><rect x="8" y="12" width="3" height="9" rx="1.3" opacity=".64"/><rect x="13" y="8" width="3" height="13" rx="1.3" opacity=".82"/><rect x="18" y="4" width="3" height="17" rx="1.3"/></g>',
  battery: '<rect x="2.3" y="6.4" width="16.7" height="11.2" rx="3" fill="currentColor" stroke="none"/><path d="M21 10.3v3.4" stroke-width="2.2"/><path d="M6 12h8" stroke="white" stroke-width="2"/>',
  sms: '<path fill="currentColor" stroke="none" d="M6 3.5h12A3.5 3.5 0 0 1 21.5 7v8a3.5 3.5 0 0 1-3.5 3.5h-7l-4.6 2.8v-2.8H6A3.5 3.5 0 0 1 2.5 15V7A3.5 3.5 0 0 1 6 3.5Z"/><path d="M7 9h10m-10 4h7" stroke="white" stroke-width="1.8"/>',
  send: '<path fill="currentColor" stroke="none" d="m2.9 4.4 18.6 6.5c1 .4.9 1.3 0 1.7L3.1 19.7c-.7.3-1.3-.3-1.1-.9l2.5-5.9 8.8-.9-8.7-1-2.6-5.7c-.3-.6.3-1.2.9-.9Z"/>',
  hardware: '<rect x="5.3" y="5.3" width="13.4" height="13.4" rx="3" fill="currentColor" stroke="none"/><rect x="9.4" y="9.4" width="5.2" height="5.2" rx="1" fill="white" stroke="none"/><path d="M9 2.8v2.4m6-2.4v2.4M9 18.8v2.4m6-2.4v2.4M2.8 9h2.4m-2.4 6h2.4m13.6-6h2.4m-2.4 6h2.4"/>',
  diagnostics: '<rect x="2.5" y="4.2" width="19" height="15.6" rx="4" fill="currentColor" stroke="none"/><path d="M5.5 12h3l1.6-3.5 3.7 7 1.8-3.5h2.9" stroke="white"/>',
  traffic: '<path fill="currentColor" stroke="none" d="M10.7 2.8v10.5h10.5A9.35 9.35 0 1 1 10.7 2.8Z"/><path fill="currentColor" stroke="none" opacity=".5" d="M13.1 2.8a9.4 9.4 0 0 1 8.1 8.1h-8.1Z"/>',
  uptime: '<circle cx="12" cy="12" r="9.6" fill="currentColor" stroke="none"/><path d="M12 6.5v5.6l3.3 2" stroke="white" stroke-width="2"/>',
  devices: '<rect x="2.3" y="3.8" width="16" height="11.6" rx="2.5" fill="currentColor" opacity=".52" stroke="none"/><path d="M5.4 18h5.9"/><rect x="14.2" y="9.3" width="7.5" height="11.4" rx="2" fill="currentColor" stroke="none"/><path d="M17.3 18h1.3" stroke="white"/>',
  terminal: '<rect x="2.8" y="4.5" width="18.4" height="15" rx="3.5" fill="currentColor" stroke="none"/><path d="m6.8 9.2 2.9 2.8-2.9 2.8m5.4.1h4.9" stroke="white"/>',
};

function glyphContent(name) {
  return filledGlyphs[name === 'clients' ? 'devices' : name] || glyphPaths[name];
}

const navigationBatteryGlyph =
  '<rect x="2.3" y="3.5" width="16.7" height="17" rx="4" fill="currentColor" stroke="none"/>' +
  '<path d="M21 9.3v5.4" stroke-width="2.2"/><path d="M6.6 12h8" stroke="white" stroke-width="2"/>';

function refreshSymbols() {
  for (const mark of app.querySelectorAll('.brand-mark')) {
    if (!mark.querySelector('.zte-glyph')) mark.innerHTML = glyph('wifi');
  }
  const loginMark = app.querySelector('.login-symbol');
  if (loginMark && !loginMark.querySelector('.zte-login-icon')) {
    const icon = document.createElement('img');
    icon.src = '/zte-login-icon.svg?v=bacc0cbc73a1';
    icon.alt = '';
    icon.width = 68;
    icon.height = 68;
    icon.className = 'zte-login-icon';
    loginMark.replaceChildren(icon);
  }
  for (const svg of app.querySelectorAll('svg[data-icon]')) {
    const name = svg.dataset.icon;
    if (!Object.hasOwn(glyphPaths, name) || (!svg.classList.contains('material-symbol') && svg.dataset.zteSymbol === name)) continue;
    svg.dataset.zteSymbol = name;
    svg.classList.remove('material-symbol');
    svg.classList.add('zte-glyph');
    svg.setAttribute('viewBox', '0 0 24 24');
    svg.setAttribute('fill', 'none');
    svg.setAttribute('stroke', 'currentColor');
    svg.setAttribute('stroke-width', '1.75');
    svg.setAttribute('stroke-linecap', 'round');
    svg.setAttribute('stroke-linejoin', 'round');
    svg.innerHTML = glyphContent(name);
  }
}

function glyph(name, content = glyphContent(name)) {
  return '<svg class="icon zte-glyph" data-glyph="' + name +
    '" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.75" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true">' +
    content + '</svg>';
}
function moduleLocation(url = new URL(location.href)) {
  const name = url.searchParams.get('module');
  const view = url.searchParams.get('view');
  if (name === 'zte-extensions') return {name, view:view === 'openlist' ? view : ''};
  if (name === 'openlist' || name === 'tail-net' || (!name && url.hash === '#tail-net')) {
    return {name:'zte-extensions', view:name === 'openlist' ? 'openlist' : ''};
  }
  if (['network-settings', 'diagnostics', 'network-tuning'].includes(name)) {
    return {name:'network-settings', view:''};
  }
  if (name === 'network-status' || (!Object.hasOwn(modules, name) && url.hash === '#network')) {
    return {name:'network-status', view:zte || view === 'mobile' || (!view && url.hash === '#network') ? 'mobile' : ''};
  }
  return {name:Object.hasOwn(modules, name) ? name : '', view:''};
}

function moduleRoute() {
  return moduleLocation().name;
}

function nativePage(name) {
  const buttons = app.querySelectorAll('[data-action="nav:' + name + '"]');
  (Array.from(buttons).find(button => button.closest('.zte-console-sidebar')) || buttons[0])?.click();
}

const nativeModulePages = {
  overview: '#page-content[data-zte-overview]',
  network: '#page-content .advanced-stack #advanced-mobile',
  more: '#page-content .segmented [data-action="adv:group:系统工具"]',
};

function modulePage(name, view) {
  return name === 'network-status' && view === 'mobile' ? 'network' : modules[name].page || 'overview';
}

function moduleURL(name, view) {
  const url = new URL(location.href);
  url.searchParams.set('module', name);
  if (view) url.searchParams.set('view', view);
  else url.searchParams.delete('view');
  url.hash = modulePage(name, view);
  return url;
}

function normalizeModuleURL() {
  const active = moduleLocation();
  if (active.name) {
    const url = moduleURL(active.name, active.view);
    if (url.href !== location.href) window.history.replaceState(null, '', url);
  }
}

function openModule(name, view = '') {
  if (zte && name === 'network-status') view = 'mobile';
  const route = modulePage(name, view);
  const url = moduleURL(name, view);
  if (url.href !== location.href) window.history.pushState(null, '', url);
  if (!app.querySelector(nativeModulePages[route])) {
    // Update the underlying page without creating a second entry for the same route.
    window.dispatchEvent(new PopStateEvent('popstate', {state:window.history.state}));
  }
  scheduleSync();
}

function moduleShortcutGlyph(name, module) {
  return glyph(module.icon || name, name === 'battery' ? navigationBatteryGlyph : undefined);
}

function syncModuleShortcut(button, name, module) {
  const labelText = module.sidebarLabel || module.label || module.title;
  let label = button.querySelector(':scope > span');
  if (!label) {
    label = document.createElement('span');
    button.append(label);
  }
  if (label.textContent !== labelText) label.textContent = labelText;
  const iconName = module.icon || name;
  const glyphEl = button.querySelector(':scope > .zte-glyph, :scope > svg.icon');
  if (!glyphEl || glyphEl.getAttribute('data-glyph') !== iconName) {
    glyphEl?.remove();
    button.insertAdjacentHTML('afterbegin', moduleShortcutGlyph(name, module));
  }
}

function moduleShortcuts(sidebar) {
  for (const [name, module] of Object.entries(modules)) {
    const parent = sidebar.querySelector('[data-navigation="' + module.group + '"]');
    if (!parent) continue;
    let button = parent.querySelector('[data-module="' + name + '"]');
    if (!button) {
      button = document.createElement('button');
      button.type = 'button';
      button.className = 'nav-item';
      button.dataset.module = name;
      button.insertAdjacentHTML('afterbegin', moduleShortcutGlyph(name, module));
      button.append(document.createElement('span'));
      parent.append(button);
    }
    syncModuleShortcut(button, name, module);
    const after = module.after;
    const previous = after && parent.querySelector('[data-module="' + after + '"], [data-action="nav:' + after + '"]');
    if (previous && button.previousElementSibling !== previous) previous.after(button);
  }
  for (const group of sidebar.querySelectorAll('.zte-nav-group[data-navigation]')) {
    for (const stale of group.querySelectorAll('[data-module]')) {
      if (!Object.hasOwn(modules, stale.dataset.module)) stale.remove();
    }
  }
}

let activeSidebar;
let sidebarScrollTop = 0;
let sidebarScrollLeft = 0;
let sidebarFocus;

function rememberSidebarScroll() {
  if (activeSidebar?.isConnected && activeSidebar.clientHeight) {
    sidebarScrollTop = activeSidebar.scrollTop;
    sidebarScrollLeft = activeSidebar.scrollLeft;
  }
}

function restoreSidebar(sidebar) {
  if (sidebar === activeSidebar) return;
  activeSidebar = sidebar;
  if (!sidebar) {
    sidebarScrollTop = sidebarScrollLeft = 0;
    sidebarFocus = undefined;
    return;
  }
  // WebAssembly can replace the entire sidebar on some routes.
  // Restore after the custom navigation groups are present.
  sidebar.scrollTop = sidebarScrollTop;
  sidebar.scrollLeft = sidebarScrollLeft;
  if (sidebarFocus && !sidebarFocus.isConnected && document.activeElement === document.body) {
    const attribute = sidebarFocus.hasAttribute('data-module') ? 'data-module' : 'data-action';
    const id = CSS.escape(sidebarFocus.getAttribute(attribute));
    sidebar.querySelector('.nav-item[' + attribute + '="' + id + '"]')?.focus({preventScroll:true});
  }
}

function showMoreMenu() {
  groupNavigation();
  const sidebar = app.querySelector('.zte-console-sidebar');
  if (!sidebar) return;
  let dialog = app.querySelector('.zte-more-menu');
  if (!dialog) {
    dialog = document.createElement('dialog');
    dialog.id = 'zte-more-menu';
    dialog.className = 'zte-more-menu';
    dialog.setAttribute('aria-labelledby', 'zte-more-heading');
    const header = document.createElement('header');
    const title = document.createElement('h2');
    title.id = 'zte-more-heading';
    title.tabIndex = -1;
    title.autofocus = true;
    title.textContent = '更多功能';
    header.append(title, dialogCloseButton(dialog, '关闭更多功能'));
    dialog.append(header, document.createElement('nav'));
    dialog.addEventListener('click', event => {
      if (event.target !== dialog) return;
      const {left, right, top, bottom} = dialog.getBoundingClientRect();
      if (event.clientX < left || event.clientX > right || event.clientY < top || event.clientY > bottom) dialog.close();
    });
    app.append(dialog);
  }
  const groups = Array.from(sidebar.querySelectorAll('.zte-nav-group'), section => section.cloneNode(true));
  for (const group of groups) {
    for (const node of group.querySelectorAll('[hidden], [inert]')) node.remove();
    for (const node of group.querySelectorAll('[id]')) node.removeAttribute('id');
  }
  dialog.querySelector('nav').replaceChildren(...groups.filter(group => group.querySelector('.nav-item')));
  if (!dialog.open) {
    dialog.scrollTop = 0;
    dialog.showModal();
  }
}

function groupNavigation() {
  const sidebar = app.querySelector('.zte-console-sidebar');
  if (!sidebar) {
    restoreSidebar(null);
    return;
  }
  if (!sidebar.dataset.grouped) {
    const names = new Map(Array.from(sidebar.children).filter(button => button.matches('.nav-item'))
      .map(button => [button.dataset.action, button]));
    sidebar.dataset.grouped = 'true';
    const groups = document.createDocumentFragment();
    for (const [kind, title, keys] of navigationGroups) {
      const entries = keys.map(key => names.get('nav:' + key)).filter(Boolean);
      if (!entries.length && !Object.values(modules).some(module => module.group === kind)) continue;
      const section = document.createElement('section');
      section.className = 'zte-nav-group';
      section.dataset.navigation = kind;
      const heading = document.createElement('p');
      heading.className = 'zte-nav-label';
      heading.textContent = title;
      section.append(heading, ...entries);
      groups.append(section);
    }
    sidebar.append(groups);
  }
  moduleShortcuts(sidebar);
  for (const item of sidebar.querySelectorAll('[data-action="nav:sms"]')) {
    const name = [...item.children].find(el => el.textContent.trim() === '短信');
    if (name) setText(name, '短信服务');
  }
  for (const item of sidebar.querySelectorAll('[data-action="nav:forward"]')) {
    const name = [...item.children].find(el => /^(?:(?:Bark|钉钉)\s*转发|转发设置|短信转发|转发)$/i.test(el.textContent.trim()));
    if (name) setText(name, '通知配置');
    if (item.hasAttribute('aria-label') && item.getAttribute('aria-label') !== '通知配置') item.setAttribute('aria-label', '通知配置');
  }
  const current = moduleRoute();
  for (const item of sidebar.querySelectorAll('[data-action="nav:network"], [data-action="nav:tail-net"]')) {
    item.hidden = true;
    item.removeAttribute('aria-current');
  }
  const selected = current
    ? sidebar.querySelector('.nav-item[data-module="' + current + '"]')
    : sidebar.querySelector('.nav-item.active[data-action^="nav:"]:not([hidden])');
  // A module can use a native page as its base without selecting that page in the sidebar.
  for (const item of sidebar.querySelectorAll('.nav-item[aria-current="page"]')) {
    if (item !== selected) item.removeAttribute('aria-current');
  }
  if (selected && selected.getAttribute('aria-current') !== 'page') selected.setAttribute('aria-current', 'page');
  restoreSidebar(sidebar);
}

function barkForm() {
  if (!password) return;
  const url = app.querySelector('form[data-submit="save-forward"] #webhook');
  if (!url) return;
  const form = url.form;
  const smsTitle = url.form.querySelector('.section-head h2');
  if (smsTitle && smsTitle.textContent !== '短信转发') smsTitle.textContent = '短信转发';
  const originalToggle = url.form.querySelector('#enabled')?.closest('label');
  if (originalToggle && originalToggle.style.display !== 'none') originalToggle.style.display = 'none';
  if (url.type !== 'text') url.type = 'text';
  url.autocomplete = 'off';
  url.spellcheck = false;
  if (url.placeholder !== 'https://api.day.app/你的设备密钥') {
    url.placeholder = 'https://api.day.app/你的设备密钥';
  }
  for (const id of ['secret', 'clear-secret']) {
    const field = app.querySelector('form[data-submit="save-forward"] #' + id)?.closest('label');
    if (field && field.style.display !== 'none') field.style.display = 'none';
  }
  const help = app.querySelectorAll('.forward-side .help-panel ol > li');
  const steps = ['在 Bark App 中复制含设备密钥的完整 HTTPS 地址。', '将完整地址填入上方的 Bark 地址并保存。'];
  for (let i = 0; i < steps.length && i < help.length; i++) {
    if (help[i].textContent !== steps[i]) help[i].textContent = steps[i];
  }
  if (form.dataset.barkSave) return;
  const device = form.querySelector('#device');
  const keyword = form.querySelector('#keyword');
  const interval = form.querySelector('#interval');
  const save = form.querySelector('button[type="submit"]');
  if (!(device && keyword && interval && save)) return;
  form.dataset.barkSave = 'true';
  const output = document.createElement('output');
  output.className = 'field-note';
  output.setAttribute('aria-live', 'polite');
  (url.closest('.zte-forward-card') || form).append(output);
  const controls = [url, device, keyword, interval];
  const lock = disabled => {
    save.disabled = disabled;
    for (const control of controls) {
      control.disabled = disabled;
      syncPickers.get(control)?.();
    }
  };
  const apply = (config, force = false) => {
    for (const [control, value] of [[url,config.barkURL],[device,config.device],[keyword,config.keyword],[interval,config.interval]]) {
      syncValue(control, value, force);
      syncPickers.get(control)?.();
    }
  };
  let saving = false, revision = 0;
  lock(true);
  const read = registerRefresh(form, async () => {
    const requested = revision;
    try {
      const {config} = await (await post('settings')).json();
      if (!form.isConnected || saving || requested !== revision) return;
      if (refreshBlocked(form)) {
        deferRefresh(form);
        return;
      }
      apply(config);
      lock(false);
      return true;
    } catch (error) {
      if (!saving && requested === revision && form.isConnected) setText(output, error.message);
      return false;
    }
  });
  form.addEventListener('submit', async event => {
    event.preventDefault();
    event.stopImmediatePropagation();
    if (saving || save.disabled) return;
    saving = true;
    revision++;
    const values = {barkURL:url.value.trim(), device:device.value, keyword:keyword.value, interval:Number(interval.value)};
    lock(true);
    showSaveResult(output, 'pending');
    try {
      const {config} = await (await post('settings', values)).json();
      apply(config, true);
      showSaveResult(output, 'success');
      const page = form.closest('#page-content');
      if (page) refreshPageData(page, {background:true});
    } catch (error) {
      showSaveResult(output, 'error', error);
    } finally {
      saving = false;
      lock(false);
    }
  }, true);
  void read();
}

function workspaceSection(title,...children) {
  const section=document.createElement('section');
  section.className='zte-device-workspace-section';
  if (title) {
    const heading=document.createElement('h4');
    heading.textContent=title;
    section.append(heading);
  }
  section.append(...children);
  return section;
}

function workspaceSummary(title, ...content) {
  const section = workspaceSection(title, ...content);
  section.classList.add('zte-fact-surface');
  return section;
}

function block(title, id, collapsible = false) {
  const section = document.createElement(collapsible ? 'details' : 'section');
  section.className = 'panel advanced-panel zte-module-panel';
  const heading = document.createElement(collapsible ? 'summary' : 'h2');
  heading.className = 'zte-section-title';
  heading.textContent = title;
  const rows = document.createElement('div');
  rows.className = 'advanced-content detail-grid';
  if (['performance','battery','radio','sim-connection','interfaces'].includes(id)) rows.classList.add('zte-reading-grid');
  rows.dataset.monitorRows = id;
  section.append(heading, rows);
  return section;
}

const overviewIcons = {cpu:'hardware', load:'diagnostics', interfaces:'globe', connections:'device-activity'};
const loadPeriods = [1, 5, 15];

function liveCardTitle(id, title) {
  return '<span class="zte-live-icon">' + glyph(overviewIcons[id] || id) + '</span>' + title;
}

function liveCard(route, id, title, body, view = '') {
  const navigation = ' data-jump="' + route + '"' + (view ? ' data-view="' + view + '"' : '');
  const content = '<span class="zte-live-title">' + liveCardTitle(id, title) +
    '<span class="zte-card-arrow" aria-hidden="true">›</span></span>' + body;
  return '<button type="button" class="panel zte-live-card"' + navigation + ' data-live-card="' + id + '">' + content + '</button>';
}

function uptimeCard() {
  const duration = '<strong class="zte-uptime" data-reading="uptime">—</strong>';
  if (!zte) return liveCard('hardware', 'uptime', '设备运行', duration);
  return '<section class="panel zte-live-card zte-uptime-card" data-live-card="uptime">' +
    '<span class="zte-live-title">' + liveCardTitle('uptime', '<span>设备运行</span>') +
    '<span class="zte-uptime-days" data-reading="uptimeDays"></span></span>' +
    '<div class="zte-uptime-main">' +
    '<div class="zte-overview-power" role="group" aria-label="设备电源">' +
    '<button type="button" class="zte-uptime-link" data-jump="hardware" title="查看设备运行详情">' + duration + '</button>' +
    '<button type="button" data-overview-power="reboot" aria-label="重启设备" title="重启设备">' + glyph('device-restart') + '</button>' +
    '<button type="button" data-overview-power="shutdown" aria-label="关机" title="关机">' + glyph('device-shutdown') + '</button>' +
    '</div></div><output class="zte-overview-power-status" aria-live="polite"></output></section>';
}

function liveRing(id) {
  return '<span class="zte-gauge" data-ring="' + id + '"><svg viewBox="0 0 100 100" aria-hidden="true">' +
    '<circle class="zte-gauge-track" cx="50" cy="50" r="42"/>' +
    '<circle class="zte-gauge-value" cx="50" cy="50" r="42" pathLength="100" stroke-dasharray="0 100"/></svg>' +
    '<strong>—</strong></span>';
}

function reportedNeighbors(radio) {
  const native = (radio.nativeNeighbors || []).filter(Boolean).map(cell => ({
    rat: {'12':'LTE', '16':'NR'}[cell.rat] || cell.rat,
    band: cell.band, pci: cell.pci, channel: cell.earfcn ?? cell.arfcn, rsrp: cell.rsrp,
  })).filter(cell => cell.pci != null || cell.channel != null);
  if (native.length) return native;
  if (radio.modemNeighbors?.length) return radio.modemNeighbors;
  return (radio.cells || []).filter(cell => cell.registered === false && (cell.pci != null || cell.channel != null));
}

function trafficMetrics(detailed = false) {
  const quota = (name, label) => '<span class="zte-quota"><small>' + label + '</small>' +
    (detailed ? '' : liveRing(name)) + '<strong data-reading="' + name + 'Used">—</strong>' +
    '<small data-reading="' + name + 'Limit">—</small>' +
    (detailed ? '<progress data-bar="' + name + '" max="100" aria-label="' + label + '限额占比" hidden></progress>' : '') + '</span>';
  const total = (name, label) => '<span class="zte-traffic-total"><small>' + label +
    '</small><strong data-reading="' + name + '">—</strong></span>';
  const daily = quota('daily', '当日已用');
  const monthly = quota('monthly', '当月已用');
  return '<span class="zte-quota-grid">' + (detailed ? monthly + daily : daily + monthly) + '</span>' +
    total('trafficTotal', '累计流量') +
    (detailed ? '<small class="hint">统计起始 <time data-reading="trafficStarted">—</time></small>' +
      '<small class="hint" data-reading="trafficSource"></small><small class="hint" data-reading="quotaAlerts"></small>' : '');
}

function mountLive(root) {
  const rate = (name, text, direction) => '<span class="zte-rate zte-rate-' + name + '">' +
    '<span class="zte-rate-label">' + glyph(direction) + text +
    '</span><span class="zte-rate-value" data-reading="' + name + '"><strong>—</strong><small></small></span></span>';
  const reading = (name, text) => '<span class="zte-live-reading"><small>' + text + '</small><strong data-reading="' + name + '">—</strong></span>';
  const meter = (name, text) => '<span class="zte-chart-metric"><small>' + text + '</small>' + liveRing(name) + '</span>';
  const resource = (name, text) => '<span class="zte-resource-usage"><span>' + text + '</span><strong data-reading="' + name + '">—</strong>' +
    '<progress data-bar="' + name + '" max="100" aria-label="' + text + '" hidden></progress>' +
    '<span class="zte-resource-capacity"><small data-reading="' + name + 'Capacity">—</small>' +
    '<small data-reading="' + name + 'Available" hidden></small></span></span>';
  const loadCard = liveCard('hardware', 'load', '系统负载',
    '<span class="zte-load-summary" title="Linux 平均负载包含可运行任务和不可中断等待任务。等于在线核心数时圆环走半圈。">' +
    loadPeriods.map(minutes => '<span class="zte-chart-metric">' +
      liveRing('load-' + minutes) + '<small>' + minutes + ' 分钟</small></span>').join('') + '</span>');
  const metrics = [
    ['clients', '在线设备', 'clients'],
    ['connections', '连接总数', 'connection-total'],
    ['processCount', '进程数', 'process-count'],
    ['tcpConnections', 'TCP 连接', 'connection-tcp'],
    ['udpConnections', 'UDP 连接', 'connection-udp'],
  ].map(([id, label, icon]) =>
    '<span class="zte-connection-metric" data-metric="' + id + '" title="' + label + '">' +
    glyph(icon) + '<span>' + label + '</span>' +
    '<strong data-reading="' + id + '">—</strong></span>').join('');
  const quick = zte ? uptimeCard() + loadCard +
    liveCard('nav:devices', 'connections', '设备活动', '<span class="zte-connection-metrics">' + metrics + '</span>')
    : uptimeCard() + liveCard('nav:devices', 'clients', '在线设备',
      '<span class="zte-metric"><strong data-reading="clients">—</strong><small data-reading="clientsSource">台 · Wi-Fi 热点</small></span>') + loadCard;
  const connectivity =
    liveCard('nav:wifi', 'wifi', 'Wi‑Fi',
      '<span class="zte-wifi-summary" data-wifi-role="hotspot" hidden><span class="zte-wifi-identity"><small>热点已开启</small>' +
      '<strong class="zte-wifi-name" data-reading="ssid"></strong></span><span class="zte-chip-row">' +
      '<small data-reading="wifiBand" hidden></small>' +
      '<small data-reading="wifiFreq" hidden></small><small data-reading="wifiChannel" hidden></small>' +
      '<small data-reading="wifiSecurity" hidden></small><small data-reading="wifiStandard" hidden></small></span>' +
      '<small class="zte-lan-address" data-reading="wifiIPv4" hidden></small></span>' +
      '<span class="zte-wifi-summary" data-wifi-role="uplink" hidden><span class="zte-wifi-identity"><small data-reading="uplinkState"></small>' +
      '<strong class="zte-wifi-name" data-reading="uplinkSSID" hidden></strong></span>' +
      '<span class="zte-chip-row" data-uplink-metrics hidden></span></span>' +
      '<span class="zte-wifi-summary" data-wifi-role="repeater" hidden><span class="zte-wifi-identity"><small>中继模式</small>' +
      '<strong class="zte-wifi-name" data-reading="repeaterSSID"></strong></span>' +
      '<span class="zte-chip-row" data-repeater-metrics></span></span>' +
      '<small data-reading="wifiState">正在读取 Wi‑Fi 状态</small>') +
    liveCard('network-status', 'signal', '<span class="zte-cellular-heading">蜂窝网络' +
      '<span data-cell-carrier hidden>｜<span data-reading="operator"></span></span>' +
      '<span data-external-cellular hidden></span></span>',
      '<span class="zte-cellular-summary"><span class="zte-cellular-state"><i aria-hidden="true"></i><strong data-reading="cellular">状态读取中</strong></span>' +
      '<span class="zte-metric"><strong data-reading="rsrp">—</strong><small>dBm · RSRP</small></span></span>' +
      '<progress data-bar="signal" max="100" aria-label="蜂窝信号强度" hidden></progress>' +
      '<span class="zte-chip-row zte-cellular-metrics">' +
      '<small data-reading="servingARFCN" hidden></small><small data-reading="servingBand" hidden></small>' +
      '<small data-reading="servingBandwidth" hidden></small><small data-reading="cellQoS">QCI / 5QI —</small>' +
      '<small title="协商速率为上网会话的最大聚合比特率（AMBR）">协商速率 <span data-reading="cellAMBR">—</span></small></span>', 'mobile');
  const powerTrafficAndCPU =
    liveCard('battery', 'battery', '电池情况',
      '<span class="zte-chart-row">' + meter('battery', '电池电量') + meter('battery-temperature', '电池温度') + '</span>' +
      '<span class="zte-overview-readings zte-battery-readings zte-overview-divider">' + reading('power', '充电状态') + reading('powerSource', '供电来源') +
      reading('batteryVoltage', '电池电压') + reading('batteryCurrent', '电池电流') + reading('chargingTime', '充电时长') +
      reading('chargeTarget', '充电目标') + reading('batteryCycles', '等效充电循环') + reading('batteryHealth', '电池健康') + '</span>') +
    '<section class="panel zte-live-card" data-live-card="traffic" aria-label="网速与流量">' +
      '<span class="zte-live-title">' + liveCardTitle('traffic', '网速与流量') + '</span>' +
      '<button type="button" class="zte-traffic-link zte-rate-grid" data-jump="network-settings" title="打开网络设置与测速">' +
      rate('download', '下载', 'down') + rate('upload', '上传', 'up') + '</button>' +
      '<div class="zte-traffic-usage zte-overview-divider"><button type="button" class="zte-traffic-link zte-traffic-metrics" data-jump="traffic" title="打开流量管理">' +
      trafficMetrics() + '</button></div></section>' +
    liveCard('hardware', 'cpu', 'CPU 详情<small data-reading="cpuOnline" hidden></small>',
      '<span class="zte-chart-row">' + meter('cpu', 'CPU 占用') + meter('cpu-temperature', 'CPU 温度') + '</span>' +
      '<span class="zte-cpu-readings zte-overview-divider"><span class="zte-chip-row"><small data-reading="cpuClock0" hidden></small>' +
      '<small data-reading="cpuClock6" hidden></small></span>' +
      '<span class="zte-core-grid" role="group" aria-label="CPU 分核占用"><small>等待采样</small></span></span>');
  const resources = liveCard('hardware', 'storage', '空间占用',
    resource('memory', '内存占用') + resource('swap', '交换空间占用') + resource('storage', '存储占用'));
  const baseStation = liveCard('network-status', 'radio', '基站详情',
      '<span class="zte-overview-readings zte-base-station-readings">' + reading('cellBand', '频段') + reading('cellBandwidth', '带宽') +
      reading('cellRAT', '接入制式') + reading('cellPCI', 'PCI') + reading('cellARFCN', 'ARFCN') + reading('cellID', '小区 ID') +
      reading('cellArea', 'TAC / LAC') + reading('cellPLMN', 'PLMN') + reading('cellAPN', 'APN') +
      reading('cellNeighbors', '已检测邻区') + reading('neighborPCIs', '同制式邻区 PCI') +
      '</span><small data-reading="cellUnavailable" hidden></small>', 'mobile');
  const interfaces = liveCard('network-status', 'interfaces', '网络接口',
      '<span class="zte-overview-interfaces" data-monitor-rows="overview-interfaces"></span><small data-reading="interfaceSummary" hidden></small>');
  root.innerHTML = '<div class="zte-overview-quick' + (zte ? ' zte-overview-summary' : '') + '">' + quick + '</div><section class="panel zte-overview-details"><h2>运行状态</h2>' +
    '<div class="zte-overview-connectivity">' + connectivity + '</div>' +
    '<div class="zte-overview-primary">' + powerTrafficAndCPU + '</div>' +
    '<div class="zte-overview-secondary">' + resources + baseStation + interfaces + '</div></section>';
  if (zte) mountOverviewPower(root);
}

function mountOverviewPower(root) {
  const buttons = root.querySelectorAll('[data-overview-power]');
  const status = root.querySelector('.zte-overview-power-status');
  for (const button of buttons) {
    button.addEventListener('click', async () => {
      const action = button.dataset.overviewPower;
      const restarting = action === 'reboot';
      const label = restarting ? '重启' : '关机';
      if (!await confirmAction(restarting ? '确认重启设备？管理连接会短暂中断。' : '确认关机？关机后需按设备电源键开机。')) return;
      for (const control of buttons) control.disabled = true;
      setText(status, '正在' + label + '…');
      try {
        await post('device/power', {action, confirmed:true});
        setText(status, '已发送' + label + '指令');
      } catch (error) {
        if (error.name === 'TypeError' || error.name === 'TimeoutError' || error.name === 'AbortError') {
          setText(status, '连接已中断，请核对设备' + label + '状态');
        } else {
          setText(status, error.message);
          for (const control of buttons) control.disabled = false;
        }
      }
    });
  }
}

function networkStatusTabs(mobile) {
  const tabs = document.createElement('nav');
  tabs.className = 'segmented zte-network-status-tabs';
  tabs.setAttribute('aria-label', '网络状态');
  for (const [view, label] of [['', '连接状态'], ['mobile', '移动网络']]) {
    const button = actionButton(label);
    button.className = 'segment';
    button.dataset.module = 'network-status';
    button.dataset.view = view;
    const active = (view === 'mobile') === mobile;
    button.classList.toggle('active', active);
    button.setAttribute('aria-pressed', String(active));
    tabs.append(button);
  }
  return tabs;
}

function speedPanel() {
  const speed = block('公网测速', 'speed');
  const content = speed.querySelector('.advanced-content');
  content.innerHTML = '<div class="zte-speed-actions"><div class="zte-speed-controls"></div>' +
    '<small class="hint">设备直连 · 单次最多约 66 MB</small></div>' +
    '<div class="zte-speed-result" role="status"><span data-speed-status></span>' +
    '<dl class="zte-speed-metrics" hidden></dl></div>';
  const select = document.createElement('select');
  select.append(new Option('优先境内', 'auto'), new Option('Cloudflare', 'cloudflare'));
  select.value = speedNode;
  select.addEventListener('change', () => {
    speedNode = select.value;
    speedResult = undefined;
    updateSpeedPanel(content);
  });
  const picker = themedSelect(select, '测速节点');
  picker.querySelector('button').setAttribute('aria-label', '测速节点');
  const test = actionButton('开始测速');
  test.dataset.speedTest = '';
  test.addEventListener('click', () => { void speedTest(); });
  content.querySelector('.zte-speed-controls').append(picker, test);
  updateSpeedPanel(content);
  return speed;
}

function sideStorePanel() {
  const card = block('SideStore 热点回环', 'sidestore-loopback');
  const content = card.querySelector('.advanced-content');
  const form = document.createElement('form');
  const controls = document.createElement('fieldset');
  const switches = document.createElement('div');
  switches.className = 'zte-loopback-switches';
  const enabled = document.createElement('input');
  const autoStart = document.createElement('input');
  for (const toggle of [enabled, autoStart]) {
    toggle.type = 'checkbox';
    toggle.setAttribute('role', 'switch');
  }
  switches.append(switchRow('启用回环', enabled), switchRow('开机自启', autoStart));
  const ip = document.createElement('input');
  ip.type = 'text';
  ip.maxLength = 15;
  ip.inputMode = 'decimal';
  ip.autocomplete = 'off';
  ip.placeholder = '10.7.0.1';
  ip.required = true;
  const save = actionButton('保存设置');
  save.type = 'submit';
  const fields = document.createElement('div');
  fields.className = 'zte-loopback-fields';
  fields.append(field('回环 IP', ip), save);
  const status = document.createElement('p');
  status.className = 'field-note';
  status.setAttribute('role', 'status');
  const feedback = document.createElement('output');
  feedback.setAttribute('aria-live', 'polite');
  controls.disabled = true;
  controls.append(switches, fields);
  form.append(controls, status, feedback);
  content.append(form);
  tip(content, '连入本设备热点，在 SideStore 中将 Device IP 设为相同地址，并关闭 Use Local VPN。');
  let saving = false;
  let timer;
  const renderStatus = info => {
    const live = info.packets > 0
      ? '已回环 ' + Number(info.packets).toLocaleString() + ' 包'
      : '规则就绪，等待回环流量';
    setText(status, info.error || (info.active ? live : info.enabled ? '等待热点就绪' : '回环已关闭'));
    clearTimeout(timer);
    const sample = () => { if (canPoll(card, sample)) void read(true); };
    if (info.enabled) timer = setTimeout(sample, 15000);
  };
  const render = (info, force = false) => {
    syncValue(ip, info.ip, force);
    syncValue(enabled, info.enabled, force);
    syncValue(autoStart, info.autoStart, force);
    renderStatus(info);
  };
  const read = readCard(card, 'network/sidestore-loopback', info => {
    if (saving) return;
    render(info);
    controls.disabled = false;
  }, status, {}, info => { if (!saving) renderStatus(info); });
  form.addEventListener('submit', async event => {
    event.preventDefault();
    if (saving) return;
    saving = controls.disabled = true;
    showSaveResult(feedback, 'pending');
    try {
      const info = await (await post('network/sidestore-loopback', {
        action:'save', enabled:enabled.checked, autoStart:autoStart.checked, ip:ip.value,
      }, 24000)).json();
      render(info, true);
      showSaveResult(feedback, 'success');
    } catch (error) {
      showSaveResult(feedback, 'error', error);
    } finally {
      saving = controls.disabled = false;
    }
  });
  return card;
}

function mount(page, mode) {
  const root = document.createElement('div');
  root.id = 'zte-device-monitor';
  root.dataset.mode = mode;
  root.moves = [];
  const move = (node, target) => {
    if (!node) return;
    const placeholder = document.createComment('');
    node.before(placeholder);
    target.append(node);
    root.moves.push([node, placeholder]);
  };
  if (mode === 'overview') {
    root.className = 'zte-live-dashboard';
    mountLive(root);
  } else {
    root.className = 'zte-module-layout';
    if (mode === 'ssh') root.append(sshPanel());
    if (mode === 'zte-extensions') mountExtensions(root);
    if (mode === 'zte-file-sharing') root.append(zteFileManager({
      settings:zteFileSharingPanels(), post, actionButton, confirmAction, registerRefresh, block, glyph,
      themedSelect, syncPickers, usageLevel
    }));
    if (mode === 'hosts') root.append(hostMappingsPanel());
    if (mode === 'zte-hotspot-loc') root.append(...zteHotspotLocPanels());
    if (mode === 'external') root.append(externalUSBPanel());
    if (mode === 'calls') root.append(callHistoryPanel());
    if (mode === 'battery') {
      const alerts = block('电量通知', 'battery-alerts');
      mountBatteryPolicy(alerts.querySelector('.advanced-content'));
      const status = document.createElement('div');
      const settings = document.createElement('div');
      status.className = settings.className = 'zte-card-column';
      status.append(block('电池状态', 'battery'), alerts);
      settings.append(chargeSettings());
      if (zte) settings.prepend(powerSavingSettings());
      root.append(status, settings);
    }
    if (mode === 'hardware') {
      const cpu = block('CPU 调度', 'cpu-controls');
      root.append(block('资源占用', 'performance'), cpu);
      bindControls(cpu, 'cpu-controls');
    }
    if (mode === 'indicators') {
      const powerAndNetwork = document.createElement('div');
      const batteryLights = document.createElement('div');
      powerAndNetwork.className = batteryLights.className = 'zte-card-column';
      const leds = block('电池灯试亮', 'led-controls');
      const network = networkIndicatorSettings();
      const scheme = indicatorSchemePanel(leds, network);
      powerAndNetwork.append(scheme, network);
      batteryLights.append(leds, batteryIndicatorSettings());
      root.append(powerAndNetwork, batteryLights);
      bindControls(leds, 'led-controls');
    }
    if (mode === 'mobile') {
      if (!zte) root.append(networkStatusTabs(true));
      move(page.querySelector(':scope > .advanced-stack'), root);
      root.append(block('蜂窝网络', 'radio'));
      if (zte) root.append(block('连接状态', 'sim-connection'), block('网络接口', 'interfaces'));
    }
    if (mode === 'traffic') {
      const traffic = block('流量统计', 'traffic');
      traffic.querySelector('.advanced-content').innerHTML = trafficMetrics(true);
      root.append(traffic);
    }
    if (mode === 'network-status') {
      root.append(networkStatusTabs(false));
      move(page.querySelector(':scope > .details.panel'), root);
      root.append(block('网络接口', 'interfaces'));
    }
  }
  if (mode === 'mobile' || mode === 'traffic') page.prepend(root);
  else page.append(root);
  return root;
}

let pendingConfirm;
function confirmAction(message, facts = []) {
  if (pendingConfirm) return Promise.resolve(false);
  const dialog=document.createElement('dialog');
  dialog.className='zte-confirm-dialog';
  dialog.setAttribute('aria-labelledby','zte-confirm-title');
  dialog.setAttribute('aria-describedby','zte-confirm-detail');
  const header=document.createElement('header'), title=document.createElement('h2'), detail=document.createElement('p');
  title.id='zte-confirm-title';
  title.tabIndex=-1;
  title.autofocus=true;
  title.textContent='确认操作';
  header.append(title);
  detail.id='zte-confirm-detail';
  detail.textContent=message;
  const buttons=document.createElement('div');
  buttons.className='zte-confirm-actions';
  const cancel=actionButton('取消'), confirm=actionButton('确认');
  confirm.className='button primary';
  confirm.dataset.actionTone = actionTone(message.replace(/^(?:确认|确定|是否)(?:要)?/, '')) ||
    document.activeElement?.dataset.actionTone || 'blue';
  buttons.append(cancel,confirm);
  dialog.append(header,detail);
  if (facts.length) {
    const list=document.createElement('dl');
    list.id='zte-confirm-facts';
    for (const [label,value] of facts) {
      const term=document.createElement('dt'), description=document.createElement('dd');
      term.textContent=label;
      description.textContent=value;
      list.append(term,description);
    }
    dialog.append(list);
    dialog.setAttribute('aria-describedby','zte-confirm-detail zte-confirm-facts');
  }
  dialog.append(buttons);
  document.body.append(dialog);
  const trigger=document.activeElement, route=location.href;
  return new Promise(resolve=>{
    pendingConfirm=dialog;
    dialog.returnFocus=trigger;
    cancel.onclick=()=>dialog.close();
    confirm.onclick=()=>dialog.close('confirm');
    const dismiss=()=>{if (dialog.open) dialog.close()};
    window.addEventListener('popstate',dismiss);
    window.addEventListener('hashchange',dismiss);
    dialog.addEventListener('close',()=>{
      window.removeEventListener('popstate',dismiss);
      window.removeEventListener('hashchange',dismiss);
      pendingConfirm=undefined;
      dialog.remove();
      if (trigger?.isConnected) trigger.focus({preventScroll:true});
      resolve(dialog.returnValue==='confirm' && location.href===route);
      queueMicrotask(resumeDeferredRefreshes);
    },{once:true});
    dialog.showModal();
    if (document.activeElement!==title) title.focus({preventScroll:true});
  });
}

// The original WebAssembly forms require a synchronous boolean. Cancel their
// first event and repeat only the same, still-connected action after consent.
let recentAction, approvedReplay;
for (const type of ['click','submit']) {
  app.addEventListener(type,event=>{
    const target=type==='submit'?event.target:event.target.closest?.('[data-action],button');
    if (!target) return;
    const action={type,target,submitter:event.submitter};
    recentAction=action;
    setTimeout(()=>{if(recentAction===action) recentAction=undefined},0);
  },true);
}
export function confirmRendererAction(message) {
  const source=recentAction;
  if (!source) return false;
  const {target,type,submitter}=source;
  if (approvedReplay?.target===target && approvedReplay.type===type && approvedReplay.message===message) {
    approvedReplay=undefined;
    return true;
  }
  const form=type==='submit'?target:target.form;
  const values=()=>form?JSON.stringify(Array.from(form.elements,e=>[e.name,e.value,e.checked])):'';
  const original=values(), action=target.dataset.action, route=location.href;
  void confirmAction(message).then(confirmed=>{
    if (!confirmed || !target.isConnected || target.disabled || action!==target.dataset.action ||
        route!==location.href || values()!==original || submitter && submitter.form!==form) return;
    const grant={target,type,message};
    approvedReplay=grant;
    try {
      if (type==='submit') form.requestSubmit(submitter || undefined);
      else target.click();
    } finally {
      setTimeout(()=>{if(approvedReplay===grant) approvedReplay=undefined},0);
    }
  });
  return false;
}

function actionTone(label) {
  if (/^(删除|移除|清空|清除|重置|恢复出厂|关机|挂断|拒接|擦除)/.test(label)) return 'red';
  if (/^(编辑|修改|改名|重命名|保存名称|切换|停止|断开|重启|停用|禁用|退出登录|关闭(?:热点|中继|数据|锁定|保护)|释放\s*IP|立即应用|刷入|升级|检查更新|恢复(?:默认|原厂|出口|试亮)|本机出口|选择网络|自动选网|解除锁定)/.test(label)) return 'orange';
  if (/^(复制|拷贝|启动|开启|启用|连接(?!状态|方式|设备|提示|详情)|拨打|拨号$|接听|回拨|恢复识别|继续通话|开始采集|热点共享|解锁|授权(?:连接|登录))/.test(label)) return 'green';
  if (/^(保存|保持配置|应用|发送|重发|立即执行|添加|加入名单|锁定|登录$|一键已读|标为已读|标为未读|下载|上传|导入|导出|开始测速|测试|检测|验证|驻网诊断|读取|读联系人|扫描|重新扫描|试亮|通知管理|刷新通知)/.test(label)) return 'blue';
  return '';
}

function actionButton(label) {
  const button = document.createElement('button');
  button.type = 'button';
  button.className = 'button quiet';
  button.textContent = label;
  const tone = actionTone(label);
  if (tone) button.dataset.actionTone = tone;
  return button;
}

function dialogCloseButton(dialog, label) {
  const button = actionButton('');
  button.className = 'zte-dialog-close';
  button.setAttribute('aria-label', label);
  button.innerHTML = '<svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" aria-hidden="true"><circle cx="12" cy="12" r="9"/><circle cx="12" cy="12" r="3.5" fill="currentColor" stroke="none"/></svg>';
  button.addEventListener('click', () => dialog.close());
  return button;
}

function showSaveResult(output, state, detail = '', operation = '保存') {
  const label = {pending:'正在' + operation, success:operation + '成功', error:operation + '失败', warning:''}[state];
  const message = detail instanceof Error ?
    (['TimeoutError','AbortError'].includes(detail.name) ? '设备响应超时，请刷新核对结果后再试' : detail.message) : detail;
  const result = output.firstElementChild?.classList.contains('zte-save-result') ?
    output.firstElementChild : document.createElement('span');
  result.className = 'zte-save-result';
  result.dataset.state = state;
  output.setAttribute('aria-live', 'polite');
  output.setAttribute('aria-atomic', 'true');
  setText(result, typeof message === 'string' && message && message !== label ? [label,message].filter(Boolean).join(' · ') : label);
  if (result.parentElement !== output) output.replaceChildren(result);
  if (state !== 'pending' && deferredRefreshes.size) queueMicrotask(resumeDeferredRefreshes);
}

function acceptedWrite(result) {
  return result.ok !== false && (result.code == null || Number(result.code) === 200);
}

async function post(path, fields = {}, timeout = 18000) {
  if (!password) throw new Error('请先登录');
  const response = await nativeFetch('/v1/' + path, {
    method: 'POST', headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify({ password, ...fields }), signal: AbortSignal.timeout(timeout),
  });
  checkSession(response);
  if (!response.ok) {
    const result = await response.json().catch(() => ({}));
    const error = new Error(result.error || result.message || '设备操作失败');
    error.status = response.status;
    throw error;
  }
  if (path === 'stock/set') {
    const result = await response.clone().json();
    if (!acceptedWrite(result)) throw new Error(result.error || result.message || result.msg || '设备未确认写入');
  }
  return response;
}

function controlRow(list, {label, accessibleLabel = label, options, kind, target}) {
  let current;
  const row = document.createElement('div');
  row.className = 'zte-control-row';
  row.dataset.control = kind;
  row.dataset.target = target;
  const name = document.createElement('span');
  name.textContent = label;
  const ranged = !Array.isArray(options);
  const select = document.createElement(ranged ? 'input' : 'select');
  if (ranged) {
    select.type = 'number';
    select.min = 0;
    select.max = options.max;
    select.step = 1;
    select.required = true;
  }
  select.setAttribute('aria-label', accessibleLabel);
  const field = ranged ? select : themedSelect(select, '请选择');
  field.querySelector('.select-trigger')?.setAttribute('aria-label', accessibleLabel);
  const button = actionButton('应用');
  button.setAttribute('aria-label', '应用 ' + accessibleLabel);
  const result = document.createElement('output');
  result.setAttribute('aria-live', 'polite');
  button.addEventListener('click', async () => {
    if (!select.reportValidity() || select.value === '' || select.value === String(current)) return;
    button.disabled = true;
    showSaveResult(result, 'pending');
    try {
      const value = select.value;
      await post('runtime/set', {kind, target, value});
      current = value;
      syncValue(select, value, true);
      showSaveResult(result, 'success', '设置已应用');
      if (kind === 'governor' || kind.endsWith('-frequency')) await list.refreshControls();
    } catch (error) {
      select.value = String(current);
      syncPickers.get(select)?.();
      showSaveResult(result, 'error', error);
    } finally {
      button.disabled = false;
    }
  });
  row.append(name, field, button, result);
  row.updateControl = entry => {
    current = entry.current;
    setText(name, entry.label);
    if (ranged) select.max = entry.options.max;
    else syncOptions(select, entry.options.map(([value, text]) => new Option(text, value)));
    syncValue(select, current);
    syncPickers.get(select)?.();
  };
  return row;
}

function tip(parent, text) {
  const paragraph = document.createElement('p');
  paragraph.className = 'hint';
  paragraph.textContent = text;
  parent.append(paragraph);
  return paragraph;
}

function bindControls(details, group) {
  const section = details.querySelector('[data-monitor-rows]');
  const list = document.createElement('div');
  if (group === 'cpu-controls') list.className = 'zte-cpu-controls';
  const status = document.createElement('output');
  status.setAttribute('aria-live', 'polite');
  status.textContent = '读取设备控制项';
  if (group === 'cpu-controls') {
    tip(section, '日常建议保留 schedutil、默认频率上下限，并让全部核心在线。上下限约束调速器可用的频率范围；修改一项后可在总览核对负载和温度。CPU0 由系统保持在线。');
  } else {
    tip(section, zte ? '电池灯有红、白、蓝三路。驱动中名为 green 的一路对应白灯。'
      : '电池灯有红、白、橙三个通道。Wi‑Fi、4G 和 5G 灯可在下方设置联动。');
    tip(section, '0 为熄灭。试亮用于确认颜色和亮度，原厂状态更新可能覆盖这次试亮。');
  }
  section.append(list, status);
  if (group === 'led-controls') {
    const restore = actionButton('恢复试亮');
    const feedback = document.createElement('output');
    feedback.setAttribute('aria-live','polite');
    restore.addEventListener('click', async () => {
      restore.disabled = true;
      try {
        await post('runtime/set',{kind:'led-restore'});
        await list.refreshControls();
        setText(feedback, '已恢复原灯光');
      } catch (error) { setText(feedback, error.message); }
      finally { restore.disabled = false; }
    });
    section.append(restore, feedback);
  }
  const renderRows = (parent, controls) => syncList(parent, controls, entry => entry.kind + ':' + entry.target,
    entry => controlRow(list, entry), (row, entry) => row.updateControl(entry));
  list.refreshControls = readCard(details, 'runtime', ({policies, cores, leds}) => {
    if (group === 'cpu-controls') {
      const groups = [];
      const governors = { schedutil: '按调度负载自动调频', ondemand: '按采样负载动态调频',
        performance: '请求允许的最高频率', powersave: '请求允许的最低频率', userspace: '手动指定频率' };
      for (const [policy, info] of Object.entries(policies)) {
        const title = info.cores ? 'CPU ' + info.cores.trim().replace(/\s+/g, '、') : policy;
        const controls = [];
        const add = (label, current, options, kind) =>
          controls.push({label, accessibleLabel:title + ' ' + label, current, options, kind, target:policy});
        const frequencies = (info.frequencies || []).map(frequency => [frequency, Number(frequency) / 1000 + ' MHz']);
        const choices = (info.choices || []).map(v => [v, governors[v] ? v + ' · ' + governors[v] : v]);
        add('调速策略', info.current, choices, 'governor');
        add('最低频率', info.min, frequencies.filter(([v]) => Number(v) <= Number(info.max)), 'min-frequency');
        add('最高频率', info.max, frequencies.filter(([v]) => Number(v) >= Number(info.min)), 'max-frequency');
        if (info.current === 'userspace') {
          add('固定频率', info.frequency,
            frequencies.filter(([v]) => Number(v) >= Number(info.min) && Number(v) <= Number(info.max)), 'fixed-frequency');
        }
        groups.push({key:policy, title, controls});
      }
      const coreControls = Object.entries(cores).map(([core, online]) =>
        ({label:core.toUpperCase(), current:online ? 1 : 0, options:[[1, '在线'], [0, '离线']], kind:'core', target:core}));
      if (coreControls.length) {
        groups.push({key:'cores', title:'核心在线', controls:coreControls});
      }
      syncList(list, groups, item => item.key, item => {
        const rows = document.createElement('div');
        const section = workspaceSection(item.title, rows);
        section.classList.add('zte-cpu-group');
        if (item.key === 'cores') section.classList.add('zte-cpu-core-group');
        return section;
      }, (section, item) => {
        setText(section.firstElementChild, item.title);
        renderRows(section.lastElementChild, item.controls);
      });
    } else {
      const controls = [];
      const colors = zte ? {red:'红',green:'白',blue:'蓝'} : {red:'红',green:'白',blue:'橙'};
      for (const [target, led] of Object.entries(leds)) {
        if (led.max > 0) controls.push({label:'电池' + colors[target] + '灯亮度（0–' + led.max + '）',
          current:led.value, options:{max:led.max}, kind:'led', target});
      }
      renderRows(list, controls);
    }
    setText(status, '');
  }, status);
}

function updateSpeedPanel(panel = app.querySelector('[data-monitor-rows="speed"]')) {
  if (!panel) return;
  panel.querySelector('[data-speed-test]').disabled = speedRunning;
  const select = panel.querySelector('select');
  select.disabled = speedRunning;
  syncPickers.get(select)?.();
  const status = panel.querySelector('[data-speed-status]');
  const metrics = panel.querySelector('.zte-speed-metrics');
  const data = speedResult;
  status.dataset.failed = String(Boolean(data?.error));
  setText(status, speedRunning ? '正在测速…' : data?.error || [data?.target, data?.targetNote].filter(Boolean).join(' · '));
  metrics.hidden = !data?.target;
  if (!data?.target) return;
  metrics.replaceChildren(...[
    ['延迟', number(data.latencyMs, ' ms', 1)],
    ...[['下载', 'download'], ['上传', 'upload']].map(([label, key]) => {
      const measured = Number.isFinite(data[key + 'Mbps']);
      return [label, measured ? formatNetworkRate(data[key + 'Mbps'] * 1000) : '未测得',
        data[key + (measured ? 'Note' : 'Error')]];
    }),
  ].map(([label, value, note]) => {
    const row = document.createElement('div');
    const title = document.createElement('dt');
    const reading = document.createElement('dd');
    title.textContent = label;
    reading.textContent = value || '—';
    row.append(title, reading);
    if (note) {
      const detail = document.createElement('dd');
      detail.className = 'zte-speed-note';
      detail.textContent = note;
      row.append(detail);
    }
    return row;
  }));
}

async function speedTest() {
  if (speedRunning) return;
  speedRunning = true;
  speedResult = undefined;
  updateSpeedPanel();
  try {
    speedResult = await (await post('speed/internet', {node:speedNode}, 47000)).json();
  } catch (error) {
    speedResult = {error:error.message || '测速失败，请稍后再试'};
  } finally {
    speedRunning = false;
    updateSpeedPanel();
  }
}

function rows(id, fields, tagName = 'div') {
  const container = panel.querySelector('[data-monitor-rows="' + id + '"]');
  if (!container) return;
  syncList(container, fields, ([label]) => label, () => {
    const row = document.createElement(tagName);
    row.className = 'list-row';
    row.append(document.createElement('span'), document.createElement('strong'));
    return row;
  }, (row, [label, value, note, operator]) => {
    setText(row.firstElementChild, label);
    if (operator) renderWfcOperator(row.children[1], operator.name, operator.wfc, operator.suffix);
    else setText(row.children[1], show(value));
    if (note !== undefined || row.children[2]) {
      const detail = row.children[2] || row.appendChild(document.createElement('small'));
      detail.hidden = !note;
      setText(detail, note);
    }
  });
}

function liveText(data, feedback) {
  const subtitle = app.querySelector('.page-heading p');
  const time = data?.sampledAt ? new Date(data.sampledAt).toLocaleTimeString('zh-CN', {hour12:false}) : '';
  const text = feedback || (time ? '实时更新 · ' + time : '正在读取设备状态');
  if (subtitle && subtitle.textContent !== text) subtitle.textContent = text;
}

function wifiBand(frequency) {
  return frequency >= 5925 ? '6 GHz' : frequency >= 4900 ? '5 GHz' : frequency >= 2400 ? '2.4 GHz' : '';
}

function uplinkMeasurements(state) {
  return Object.entries({
    band:wifiBand(state.frequency), standard:state.standard, frequency:number(state.frequency, ' MHz'),
    signal:number(state.rssi, ' dBm'), speed:Number.isFinite(state.linkSpeed) && state.linkSpeed >= 0 ? formatNetworkRate(state.linkSpeed * 1000) : '', ip:state.ip,
  }).filter(([,value]) => value);
}

function repeaterMeasurements(state) {
  if (state.enabled !== true) return [];
  return Object.entries({
    band:wifiBand(state.frequency), channel:state.channel && '信道 ' + state.channel,
    security:state.security, gateway:state.address && '网关 ' + state.address, subnet:state.subnet,
    clients:Number.isInteger(state.clients) ? state.clients + ' 台在线' : '',
  }).filter(([,value]) => value);
}

function syncWiFiChips(container, measurements) {
  container.hidden = !measurements.length;
  syncList(container, measurements, ([key]) => key, () => document.createElement('small'),
    (chip, [,value]) => setText(chip, value));
}

function renderCoreBars(cores) {
  const grid = panel.querySelector('.zte-core-grid');
  if (!Array.isArray(cores) || !cores.length) return;
  syncList(grid, cores.map((core, index) => ({core, index})), item => item.index, ({index}) => {
    const row = document.createElement('span');
    row.className = 'zte-core-row';
    const label = document.createElement('small');
    label.textContent = 'CPU' + index;
    const progress = document.createElement('progress');
    progress.max = 100;
    progress.setAttribute('aria-label', label.textContent + ' 占用');
    row.append(label, progress, document.createElement('strong'));
    return row;
  }, (row, {core}) => {
    const [, progress, reading] = row.children;
    const measured = !core.offline && Number.isFinite(core.percent);
    const value = measured ? Math.max(0, Math.min(100, core.percent)) : 0;
    progress.hidden = !measured;
    if (measured && progress.value !== value) progress.value = value;
    setText(reading, core.offline ? '离线' : measured ? number(value, '%') : '—');
  });
}

function renderRing(container, name, value, text = number(value, '%') || '—', level = usageLevel(value)) {
  const ring = container.querySelector('[data-ring="' + name + '"]');
  const arc = ring.querySelector('.zte-gauge-value');
  const dash = (Number.isFinite(value) ? Math.max(0, Math.min(100, value)) : 0) + ' 100';
  if (arc.getAttribute('stroke-dasharray') !== dash) arc.setAttribute('stroke-dasharray', dash);
  if (name !== 'battery') ring.dataset.usageLevel = level;
  if (ring.lastElementChild.textContent !== text) ring.lastElementChild.textContent = text;
  return ring;
}

function renderTemperatureRing(container, name, celsius, ceiling, warm, hot) {
  const valid = Number.isFinite(celsius);
  const level = !valid ? 'unknown' : celsius >= hot ? 'high' : celsius >= warm ? 'medium' : 'normal';
  const text = valid ? number(celsius, '°C', Math.abs(celsius) >= 100 ? 0 : 1) : '—';
  renderRing(container, name, valid ? celsius / ceiling * 100 : null, text, level);
}

function renderTraffic(container, traffic = {}, quotaAlerts) {
  if (!container) return;
  const update = (name, value) => {
    const field = container.querySelector('[data-reading="' + name + '"]');
    if (field && field.textContent !== value) field.textContent = value;
  };
  update('trafficTotal', dataVolume(traffic.totalMB));
  const started = container.querySelector('[data-reading="trafficStarted"]');
  if (started) {
    const source = {android:'本机 Android 蜂窝统计 · 按设备时区，累计取自系统保留记录',
      factory:'原厂接口用量 · 本机统计读取中'}[traffic.source];
    update('trafficSource', source || '流量统计读取中');
    const policy = quotaAlerts?.blocked ? '已达月流量限额，蜂窝数据已关闭'
      : quotaAlerts?.active ? '月流量达到 50%、80%、90%、100% 时通知，到 100% 关闭蜂窝数据'
      : '启用月流量限额后自动提醒与断网';
    update('quotaAlerts', [policy, quotaAlerts?.configured === false && quotaAlerts?.active ? '等待配置 Bark'
      : quotaAlerts?.pending ? '有待发送通知' : '', quotaAlerts?.error].filter(Boolean).join(' · '));
    const timestamp = Number.isFinite(traffic.startedAt) ? new Date(traffic.startedAt) : null;
    if (timestamp) {
      started.dateTime = timestamp.toISOString();
      const locale = {hour12:false};
      if (traffic.timeZone) locale.timeZone = traffic.timeZone;
      update('trafficStarted', timestamp.toLocaleString('zh-CN', locale));
    } else {
      started.removeAttribute('datetime');
      update('trafficStarted', '—');
    }
  }
  for (const name of ['daily', 'monthly']) {
    const {usedMB, limitMB, unlimited} = traffic[name] || {};
    const ratio = Number.isFinite(usedMB) && limitMB > 0 && !unlimited ? usedMB * 100 / limitMB : null;
    const percent = ratio > 0 && ratio < 0.1 ? '<0.1%' : number(ratio, '%', 1);
    const progress = container.querySelector('[data-bar="' + name + '"]');
    update(name + 'Used', dataVolume(usedMB));
    update(name + 'Limit', unlimited ? (progress ? '未设置限额' : '') : limitMB > 0
      ? '限额 ' + dataVolume(limitMB) + (percent && (progress || ratio > 100) ? ' · ' + percent : '') : '限额读取中');
    if (!progress) {
      const ring = renderRing(container, name, ratio, unlimited ? '∞' : ratio > 100 ? '100%+' : percent || '—');
      ring.toggleAttribute('data-unlimited', unlimited === true);
      continue;
    }
    progress.hidden = ratio === null;
    if (ratio !== null) {
      progress.value = Math.min(ratio, 100);
      progress.dataset.usageLevel = usageLevel(ratio);
    }
  }
}

function renderWfcOperator(node, name, wfc, suffix = '') {
  if (!node) return;
  const {registered, received, delivered, nativeIMS, tunnel, sms} = wfcSignals(wfc);
  const level = wfc?.enabled ? (sms.downlinkInterrupted ? 'unavailable' : received || delivered ? 'ready' : registered || nativeIMS || tunnel ? 'waiting' : 'unavailable') : '';
  const title = sms.downlinkInterrupted ? 'IMS 接收连接中断，正在恢复' : received && delivered ? '本次连接已验收件及送达' : received ? '本次连接已收到 Wi-Fi 短信' :
    delivered ? '本次连接有 Wi-Fi 短信已送达' : registered ? 'IMS 已注册，短信待验证' :
    nativeIMS ? '系统 IMS 已注册，通话待验证' : tunnel ? 'ePDG 已建立，IMS 待注册' : 'Wi-Fi Calling 未就绪';
  const parts = [name, suffix, level, title].join('|');
  if (node.dataset.wfcOperator === parts) return;
  node.dataset.wfcOperator = parts;
  node.replaceChildren(document.createTextNode(name || (!suffix && !level ? '—' : '')));
  if (level) {
    const badge = document.createElement('span');
    badge.className = 'zte-wfc-badge';
    badge.dataset.state = level;
    badge.title = title;
    badge.setAttribute('role', 'img');
    badge.setAttribute('aria-label', badge.title);
    badge.innerHTML = glyph('wifi-calling');
    node.append(badge);
  }
  if (suffix) node.append(document.createTextNode((name || level ? ' · ' : '') + suffix));
}

const wfcUnderlayLabels = {auto:'自动选择', wifi:'上联 Wi-Fi', external:'扩展设备网卡', cellular:'本机移动数据'};

function wfcUnderlaySelect(alternate) {
  const select = document.createElement('select');
  select.append(...['auto','wifi',alternate].map(key => new Option(wfcUnderlayLabels[key], key)));
  return select;
}

function wfcSIPTransportSelect() {
  const select = document.createElement('select');
  select.append(new Option('TCP','tcp'), new Option('UDP','udp'));
  return select;
}

function wfcSignals(wfc) {
  const preference = wfc?.underlay || 'auto';
  const sms = wfc?.wifiSMS || {};
  const explicit = preference === 'external' || preference === 'cellular';
  const systemWiFi = !explicit && wfc?.wifiConnected;
  const source = wfc?.activeUnderlay || sms.underlay ||
    (systemWiFi === true ? 'wifi' : explicit && wfc?.underlayAvailable ? preference : '');
  const available = wfc?.underlayAvailable ?? (explicit || preference === 'auto' && systemWiFi === false ? undefined : systemWiFi);
  const connected = available === true;
  const systemTunnel = source === 'wifi' && wfc?.tunnelAttached === true;
  const tunnel = connected && (sms.tunnel === true || systemTunnel);
  const registered = connected && sms.registered === true;
  const nativeIMS = connected && systemTunnel && wfc.imsRegistered === true;
  return {available, source, connected, sms, tunnel, registered, nativeIMS,
    received: registered && sms.receivedAt > 0, delivered: registered && sms.sendState === 'delivered'};
}

function renderLive() {
  liveText(telemetry);
  if (!telemetry) return;
  const set = (id, value) => {
    const node = panel.querySelector('[data-reading="' + id + '"]');
    if (value === '—') value = '读取中';
    if (node && node.textContent !== value) node.textContent = value;
  };
  const {cpu, cpuCores, cpuCelsius, cpuOnline, cpuClocks = {}, memory = {}, storage = {}, battery = {}, rates = {}, traffic = {}, signal = {},
    clients, sampledAt, uptime, load, operator, wifi = {}, wifiUplink = {}, wifiRepeater = {}, cellular = {}, radio = {}, interfaces = []} = telemetry;
  const freshSample = panel.lastSample !== sampledAt;
  panel.lastSample = sampledAt;
  const bar = (name, value, level = usageLevel(value)) => {
    const progress = panel.querySelector('[data-bar="' + name + '"]');
    progress.value = Number.isFinite(value) ? Math.max(0, Math.min(value, 100)) : 0;
    progress.hidden = !Number.isFinite(value);
    progress.dataset.usageLevel = level;
    return progress;
  };
  if (!zte) renderNetworkRates(panel, rates);
  const clock = amount => String(Math.floor(amount)).padStart(2, '0');
  const days = Math.floor(uptime / 86400);
  const uptimeDays = Number.isFinite(uptime) && days > 0 ? days + ' 天' : '';
  const uptimeClock = Number.isFinite(uptime)
    ? [uptime / 3600 % 24, uptime / 60 % 60, uptime % 60].map(clock).join(':')
    : '—';
  set('uptimeDays', uptimeDays);
  set('uptime', !zte && uptimeDays ? uptimeDays + ' ' + uptimeClock : uptimeClock);
  for (const [index, minutes] of loadPeriods.entries()) {
    const average = load?.[index];
    const perCore = Number.isFinite(average) && cpuOnline > 0 ? average / cpuOnline : null;
    // Keep the arc responsive when the average load exceeds the number of cores.
    const arc = perCore === null ? null : 100 * perCore / (1 + perCore);
    const level = perCore === null ? 'unknown' : perCore >= 2 ? 'high' : perCore >= 1 ? 'medium' : 'normal';
    renderRing(panel, 'load-' + minutes, arc, number(average, '', average >= 100 ? 0 : 2) || '—', level);
  }
  const enabled = wifi.state === 'ENABLED';
  const inactive = wifi.state === 'DISABLED' || wifi.state === 'UNINITIALIZED';
  const uplinkConnected = wifiUplink?.connected === true;
  const uplinkEnabled = wifiUplink?.enabled === true || uplinkConnected;
  const repeaterEnabled = wifiRepeater.enabled === true;
  panel.querySelector('[data-wifi-role="hotspot"]').hidden = !enabled;
  panel.querySelector('[data-wifi-role="uplink"]').hidden = !uplinkEnabled;
  panel.querySelector('[data-wifi-role="repeater"]').hidden = !repeaterEnabled;
  set('ssid', enabled ? wifi.ssid || '无线热点' : '');
  set('repeaterSSID', repeaterEnabled ? wifiRepeater.ssid : '');
  set('uplinkState', uplinkConnected ? 'Wi‑Fi 上联已连接' : wifiUplink?.connected === false ? 'Wi‑Fi 上联未连接' : 'Wi‑Fi 上联已开启');
  const optional = (name, value) => {
    const node = panel.querySelector('[data-reading="' + name + '"]');
    node.hidden = !value;
    if (value) set(name, value);
  };
  optional('wifiFreq', enabled ? number(wifi.freq, ' MHz') : '');
  optional('wifiChannel', enabled && wifi.channel ? '信道 ' + wifi.channel : '');
  optional('wifiBand', enabled ? wifiBand(wifi.freq) : '');
  optional('wifiSecurity', enabled ? wifi.security || '加密方式读取中' : '');
  optional('wifiStandard', enabled && wifi.standard);
  optional('wifiIPv4', enabled && wifi.ipv4 ? '热点地址 ' + wifi.ipv4 : '');
  optional('uplinkSSID', uplinkConnected && wifiUplink.ssid);
  const measurements = uplinkConnected ? uplinkMeasurements(wifiUplink) : [];
  const security = {open:'开放', owe:'OWE', wpa2:'WPA2', wpa3:'WPA3'};
  if (uplinkConnected && security[wifiUplink.security]) measurements.push(['security', security[wifiUplink.security]]);
  syncWiFiChips(panel.querySelector('[data-uplink-metrics]'), measurements);
  syncWiFiChips(panel.querySelector('[data-repeater-metrics]'), repeaterMeasurements(wifiRepeater));
  for (const name of ['ssid','uplinkSSID','repeaterSSID']) {
    const ssid = panel.querySelector('[data-reading="' + name + '"]');
    if (ssid.title !== ssid.textContent) ssid.title = ssid.textContent;
  }
  optional('wifiState', repeaterEnabled ? '' : inactive ? (!uplinkEnabled && wifiUplink?.enabled === false ? '热点和上联均已关闭' : '热点已关闭')
    : !enabled && !uplinkEnabled ? 'Wi‑Fi 状态读取中' : '');
  for (const [name, total, available, unit] of [
    ['memory', memory.total, memory.available, mib], ['swap', memory.swapTotal, memory.swapFree, mib],
    ['storage', storage.total, storage.available, gib],
  ]) {
    const used = Number.isFinite(total) && Number.isFinite(available) && available >= 0 && available <= total ? total - available : null;
    const ratio = used === null || total === 0 ? null : used / total * 100;
    set(name, number(ratio, '%') || '—');
    set(name + 'Capacity', used === null ? '—' : name === 'swap' && total === 0 ? '未启用交换空间' : unit(used) + ' / ' + unit(total));
    optional(name + 'Available', ratio === null ? '' : '可用 ' + unit(available));
    bar(name, ratio);
  }
  renderTraffic(panel.querySelector('[data-live-card="traffic"]'), traffic);
  renderRing(panel, 'cpu', cpu);
  renderRing(panel, 'battery', battery.percent);
  renderTemperatureRing(panel, 'cpu-temperature', cpuCelsius, 100, 60, 80);
  renderTemperatureRing(panel, 'battery-temperature', battery.present === false ? null : battery.celsius, 60, 40, 45);
  renderCoreBars(cpuCores);
  optional('cpuOnline', Number.isFinite(cpuOnline) && Array.isArray(cpuCores) ? '在线 ' + cpuOnline + ' / ' + cpuCores.length + ' 核' : '');
  optional('cpuClock0', Number.isFinite(cpuClocks.policy0) ? 'CPU 0–5 · ' + number(cpuClocks.policy0, ' MHz') : '');
  optional('cpuClock6', Number.isFinite(cpuClocks.policy6) ? 'CPU 6–7 · ' + number(cpuClocks.policy6, ' MHz') : '');
  set('clients', number(clients, '') || '—');
  if (zte) {
    const counts = telemetry.connections || {};
    set('connections', number(counts.total, '') || '—');
    set('tcpConnections', number(counts.tcp, '') || '—');
    set('udpConnections', number(counts.udp, '') || '—');
    set('processCount', Number.isInteger(telemetry.processCount) ? String(telemetry.processCount) : '—');
  } else {
    set('clientsSource', repeaterEnabled ? '台 · Wi-Fi 中继' : '台 · Wi-Fi 热点');
  }
  const rsrp = Number.isFinite(signal.rsrp) && signal.rsrp < 0 && cellular.state !== 'airplane' ? signal.rsrp : null;
  set('rsrp', number(rsrp, '') || '—');
  // Use a fixed display scale from −120 dBm to −80 dBm and keep the measured RSRP alongside it.
  const strength = rsrp === null ? null : (rsrp + 120) * 2.5;
  const signalBar = bar('signal', strength, strength >= 65 ? 'strong' : strength >= 35 ? 'fair' : 'weak');
  if (rsrp === null) signalBar.removeAttribute('aria-valuetext');
  else signalBar.setAttribute('aria-valuetext', rsrp + ' dBm RSRP');
  const operatorLine = panel.querySelector('[data-reading="operator"]');
  operatorLine.parentElement.hidden = !operator;
  operatorLine.title = operator || '';
  renderWfcOperator(operatorLine, operator, telemetry.wifiCalling);
  const extensionOperators=(telemetry.externalCellular || [])
    .filter(row=>row.wifiCalling?.enabled || ['1','5','6','7','9','10','3'].includes(row.registration));
  const extensionLine=panel.querySelector('[data-external-cellular]');
  extensionLine.hidden=!extensionOperators.length;
  syncList(extensionLine, extensionOperators, row => row.id, () => {
    const entry = document.createElement('span');
    entry.append('｜', document.createElement('span'));
    return entry;
  }, (entry, row) => {
    const name = row.registration === '3' ? (row.name || '扩展设备') + ' · ' + simRegistration(row)
      : row.operatorName || (row.wifiCalling?.enabled ? row.name || '扩展设备' : '读取中');
    renderWfcOperator(entry.lastElementChild, name, row.wifiCalling);
  });
  const cellularLabel = {connected:'已连接', disconnected:'数据未连接', airplane:'飞行模式', wifi:'Wi‑Fi 上行',
    'no-service':'无蜂窝服务', 'no-sim':'SIM 未识别', switching:'正在切换 Profile'}[cellular.state];
  const network = cellular.state === 'connected' && radio.mode ? radio.mode : cellular.network;
  set('cellular', [cellularLabel, network === '5G' ? '5G NR' : network].filter(Boolean).join(' · ') || '状态读取中');
  panel.querySelector('[data-live-card="signal"]').dataset.cellularState = cellular.state || 'unknown';
  const qos = radio.internetQoS;
  set('cellQoS', qos?.kind && Number.isFinite(qos.value) ? qos.kind + ' ' + qos.value : 'QCI / 5QI —');
  const planRates = [['↓', qos?.ambrDownKbps], ['↑', qos?.ambrUpKbps]];
  set('cellAMBR', planRates.map(([direction, rate]) => {
    const text = formatNegotiatedRate(rate);
    return text && direction + text;
  }).filter(Boolean).join(' ') || '—');
  const cell = radio.serving || {};
  const neighbors = reportedNeighbors(radio);
  const neighborCount = neighbors.length || Array.isArray(radio.modemNeighbors) ? neighbors.length + ' 个' : '';
  const pcis = [...new Set(neighbors.filter(item => item.rat === cell.rat && item.pci != null).map(item => item.pci))];
  const cellSummary = [['servingARFCN', 'ARFCN', cell.channel],
    ['servingBand', '频段', radio.band], ['servingBandwidth', '带宽', radio.bandwidth]];
  for (const [name, label, value] of cellSummary) {
    optional(name, value != null && value !== '' ? label + ' ' + value : '');
  }
  const radioFields = [['cellBand', radio.band], ['cellBandwidth', radio.bandwidth], ['cellID', cell.id],
    ['cellPCI', cell.pci], ['cellARFCN', cell.channel], ['cellArea', cell.area], ['cellAPN', radio.c_apn],
    ['cellPLMN', cell.mcc && cell.mnc ? cell.mcc + cell.mnc : ''],
    ['cellRAT', cell.rat === 'NR' ? '5G NR' : cell.rat], ['cellNeighbors', neighborCount || (cell.rat ? '读取中' : '')],
    ['neighborPCIs', pcis.length ? pcis.slice(0, 4).join(' · ') + (pcis.length > 4 ? ' 等' : '') : '']];
  let hasRadio = false;
  for (const [name, value] of radioFields) {
    const known = value != null && value !== '';
    panel.querySelector('[data-reading="' + name + '"]').parentElement.hidden = !known;
    if (!known) continue;
    set(name, String(value));
    hasRadio = true;
  }
  panel.querySelector('[data-live-card="radio"] .zte-overview-readings').hidden = !hasRadio;
  optional('cellUnavailable', hasRadio ? '' : cellular.state === 'airplane' ? '飞行模式已开启' : '正在读取基站数据');
  const addresses = interfaces.slice(0, 4).map(({name, addresses, rx, tx}) => {
    const address = addresses.find(ip => !ip.includes(':')) || addresses[0];
    const totals = [['收', rx], ['发', tx]].filter(([, value]) => Number.isFinite(value))
      .map(([direction, value]) => direction + ' ' + dataVolume(value / 1048576)).join(' · ');
    return [name, address.split('/')[0], totals];
  });
  rows('overview-interfaces', addresses, 'span');
  optional('interfaceSummary', addresses.length ? interfaces.length + ' 个活动接口' +
    (interfaces.length > addresses.length ? ' · 显示前 ' + addresses.length + ' 个' : '') +
    (addresses.some(([, , totals]) => totals) ? ' · 接口累计收发' : '') : '正在读取活动接口');
  const duration = seconds => {
    const minutes = Math.floor(seconds / 60);
    return minutes === 0 ? '不到 1 分钟' : minutes < 60 ? minutes + ' 分钟'
      : Math.floor(minutes / 60) + ' 小时 ' + minutes % 60 + ' 分';
  };
  set('power', displayedBatteryState(battery));
  set('powerSource', battery.powerConnected === false ? (battery.present === false ? '—' : '电池') :
    (battery.power || []).map(source => powerSource[source]).filter(Boolean).join(' / ') || '—');
  set('batteryVoltage', number(battery.mv, ' mV') || '—');
  set('batteryCurrent', (battery.ma > 0 ? '+' : '') + (number(battery.ma, ' mA') || '—'));
  set('batteryHealth', batteryHealth[battery.health] || battery.health || '—');
  set('chargingTime', Number.isFinite(battery.chargingSeconds)
    ? (battery.chargingStartObserved ? '' : '已观测 · ') + duration(battery.chargingSeconds)
    : battery.state === 'Charging' ? '等待采样' : batteryState[battery.state] ? '当前未充电' : '—');
  set('chargeTarget', battery.chargingLimit > 0 ? '限充至 ' + battery.chargingLimit + '%'
    : Number.isFinite(battery.secondsUntilFull) ? '约 ' + duration(battery.secondsUntilFull) + ' 充满' : '—');
  set('batteryCycles', number(battery.gaugeCycles, ' 次', 3) || '—');
  panel.querySelector('[data-live-card="battery"]').dataset.batteryLevel = batteryLevel(battery.percent);
  if (freshSample) {
    headerStatus = {...headerStatus, percent:battery.percent, batteryState:battery.state, present:battery.present};
    renderHeader();
  }
}

const monitoredModes = new Set(['overview', 'battery', 'hardware', 'indicators', 'mobile', 'traffic', 'network-status']);

function render() {
  if (!panel?.isConnected || !monitoredModes.has(panel.dataset.mode)) return;
  if (panel.dataset.mode === 'indicators') {
    if (telemetry?.battery) showBatteryIndicator(panel.querySelector('[data-battery-indicator-status]'), telemetry.battery);
    if (telemetry?.network) showNetworkIndicators(panel.querySelector('[data-network-indicator-status]'), telemetry.network);
    return;
  }
  if (panel.dataset.mode === 'overview') {
    renderLive();
    return;
  }
  if (zte && panel.dataset.mode === 'network-status') {
    const wifi = telemetry?.wifi;
    const relay = telemetry?.wifiRepeater;
    const details = [...panel.querySelectorAll('.details.panel .list-row')];
    const row = details.find(node =>
      node.firstElementChild?.textContent.trim() === 'Wi-Fi 频段');
    const value = row?.querySelector('strong');
    if (value) {
      const text = !telemetry ? '等待采样' : relay?.enabled ? wifiBand(relay.frequency) || '读取中'
        : wifi?.state === 'DISABLED' ? '热点已关闭'
        : wifi?.state === 'ENABLED' ? wifiBand(wifi.freq) || '读取中' : '读取中';
      setText(value, text);
    }
    const operator = details.find(node => node.firstElementChild?.textContent.trim() === '运营商');
    if (telemetry?.wifiCalling?.operator) {
      renderWfcOperator(operator?.querySelector('strong'), telemetry.wifiCalling.operator, telemetry.wifiCalling);
    }
  }
  if (panel.dataset.mode === 'mobile') renderCellularRows();
  if (!telemetry) {
    for (const id of ['performance', 'battery', 'sim-connection', 'interfaces']) rows(id, [['设备状态', '等待采样']]);
    return;
  }
  const { cpu = {}, memory = {}, battery = {}, charging, cpuCelsius, storage = {}, interfaces = [] } = telemetry;
  if (zte && panel.dataset.mode === 'mobile') {
    const connection = telemetry.connection || {};
    const hotspot = connection.wifi || {};
    const uplink = connection.wifiUplink || {};
    const relay = connection.wifiRepeater || {};
    rows('sim-connection', [
      [relay.enabled ? '中继网关' : '管理网关', relay.enabled ? relay.address : hotspot.ipv4],
      ['IPv4', connection.ipv4], ['IPv6', connection.ipv6],
      ['Wi-Fi 名称', relay.enabled ? relay.ssid : hotspot.state === 'ENABLED' ? hotspot.ssid : uplink.connected ? uplink.ssid : '热点已关闭'],
      ['Wi-Fi 频段', wifiBand(relay.frequency || hotspot.freq || uplink.frequency)],
      ['已连接设备', Number.isFinite(connection.clients) ? connection.clients + ' 台' : ''],
      ['设备状态', relay.enabled ? 'Wi-Fi 中继' : uplink.connected ? 'Wi-Fi 上联' : hotspot.state === 'ENABLED' ? '热点已开启' : '热点已关闭'],
    ]);
  }
  if (zte && panel.dataset.mode === 'mobile') {
    const wfc = telemetry.selectedWiFiCalling || telemetry.wifiCalling;
    const wfcCard = app.querySelector('#zte-sim-profiles .advanced-content');
    if (wfc && String(wfc.slot) === wfcCard?.dataset.wfcSlot) wfcCard.applyWiFiCalling?.(wfc);
    else wfcCard?.markWiFiCallingStale?.();
    const carrier = app.querySelector('[data-zte-operator]');
    if (carrier) carrier.hidden = !telemetry.wifiCalling?.operator;
    renderWfcOperator(carrier, telemetry.wifiCalling?.operator, telemetry.wifiCalling);
  }
  renderTraffic(panel.querySelector('[data-monitor-rows="traffic"]'), telemetry.traffic, telemetry.quotaAlerts);
  if (panel.dataset.mode === 'traffic') {
    panel.parentElement.querySelector('#advanced-traffic > .advanced-content')?.updateTrafficLimits?.(telemetry.traffic);
  }
  const liveCharge = panel.querySelector('#zte-charge-settings output.charge-state');
  if (liveCharge && charging) showCharging(liveCharge, charging);
  const indicator = panel.querySelector('[data-battery-indicator-status]');
  if (indicator && telemetry.indicator) showBatteryIndicator(indicator, telemetry.indicator);
  const networkLED = panel.querySelector('[data-network-indicator-status]');
  if (networkLED && telemetry.networkLED) showNetworkIndicators(networkLED, telemetry.networkLED);
  const memoryUsed = Number.isFinite(memory.available) && memory.total > 0 ? memory.total - memory.available : null;
  const uptime = telemetry.uptime;
  rows('performance', [
    ['CPU 总占用', number(cpu.cpu?.percent, '%', 1)],
    ...Object.entries(cpu).filter(([key]) => key !== 'cpu').sort().map(([key, core]) =>
      [key.toUpperCase(), core.online === false ? '离线' : [number(core.percent, '%', 1), number(core.mhz, ' MHz')].filter(Boolean).join(' · ')]),
    ['CPU 温度', number(cpuCelsius, ' °C', 1)],
    ['内存已用 / 总量', memoryUsed != null ? mib(memoryUsed) + ' / ' + mib(memory.total) + ' · ' + number(memoryUsed * 100 / memory.total, '%', 1) : ''],
    ['可用内存', mib(memory.available)],
    ['交换空间已用 / 总量', memory.swapTotal != null && memory.swapFree != null ? mib(memory.swapTotal - memory.swapFree) + ' / ' + mib(memory.swapTotal) : ''],
    ['存储可用 / 总量', storage.available != null ? gib(storage.available) + ' / ' + gib(storage.total) : ''],
    ['运行时间', Number.isFinite(uptime) ? Math.floor(uptime / 86400) + ' 天 ' + Math.floor(uptime / 3600 % 24) + ' 小时 ' + Math.floor(uptime / 60 % 60) + ' 分钟' : ''],
  ]);
  rows('battery', battery.present === false ? [['电池', '未检测到']] : [
    ['电量', number(battery.percent, '%')], ['充电状态', displayedBatteryState(battery, charging?.paused)],
    ['外部电源', battery.powerConnected === true ? (battery.power || []).map(source => powerSource[source] || source).join(' / ')
      : battery.powerConnected === false ? '未接入' : '读取中'],
    ['健康状态', batteryHealth[battery.health] || battery.health], ['温度', number(battery.celsius, ' °C', 1)],
    ['端电压', number(battery.mv, ' mV')], ['实时电流', number(battery.ma, ' mA', 1)],
    ['平均电流', number(battery.avgMa, ' mA', 1)], ['估算剩余容量', number(battery.remainingMah, ' mAh')],
    ['学习满充容量', number(battery.fullMah, ' mAh')],
    ['等效充电循环', number(battery.gaugeCycles, ' 次', 3) || '暂无法确认计数单位'],
    ['电量计原始计数', Number.isFinite(battery.gaugeCycleRaw) ? battery.gaugeCycleRaw + (Number.isFinite(battery.gaugeCycles) ? '（每 1000 单位为一次）' : '') : ''],
  ]);
  rows('interfaces', interfaces.length ? interfaces.map(iface =>
    [iface.name, [iface.addresses.join(', '), iface.rx != null && iface.tx != null ? '收 ' + mib(iface.rx) + ' / 发 ' + mib(iface.tx) : ''].filter(Boolean).join(' · ')]) : [['网络接口', '']]);
}

function renderCellularRows() {
  const mainSIM = panel.closest('#page-content')?.zteSIMInventory;
  const identifiers = zte ? [
    ['IMEI', mainSIM?.imei || '读取中'],
    ['ICCID', mainSIM?.iccid],
    ['IMSI', mainSIM?.imsi],
    ['手机号码', mainSIM?.phoneNumber],
  ].filter(([,value]) => value) : [];
  if (!telemetry) return rows('radio', [...identifiers, ['设备状态', '等待采样']]);
  const radio = telemetry.radio || {};
  const cell = radio.serving || {};
  const carrier = radio.nws || telemetry.wifiCalling?.operator;
  const rat = radio.mode || (cell.rat === 'NR' ? '5G NR' : cell.rat);
  const neighbors = reportedNeighbors(radio);
  const signalRows = [['LTE', [radio.rsrp, radio.rsrq, radio.sinr]],
    ['NR', [radio.ss_rsrp, radio.ss_rsrq, radio.ss_sinr]]].filter(([,values]) => values.some(value => value != null));
  const recovery = telemetry.nrRecovery;
  const recoveryStatus = recovery && {
    '5g':'已连接 5G', unarmed:'等待首次观测到 5G', waiting:'等待回切',
    trying:'正在尝试 5G', restoring:'正在恢复原选网模式', manual:'已手动关闭 5G',
    restricted:'系统当前限制 5G', 'data-off':'移动数据关闭', unavailable:'等待蜂窝驻网',
  }[recovery.status];
  const recoveryResult = recovery && {
    recovered:'已恢复 5G', 'not-recovered':'未确认恢复 5G', failed:'选网请求失败', interrupted:'验证中断',
    verifying:'正在核对 5G 数据会话', attempting:'正在尝试', 'restore-pending':'等待恢复原选网模式',
  }[recovery.result];
  const nextRecovery = recovery?.nextAttempt && recovery.nextAttempt > Date.now()
    ? new Date(recovery.nextAttempt).toLocaleTimeString('zh-CN', {hour12:false}) : '';
  rows('radio', [
    ...identifiers,
    ['运营商 / 制式', [carrier, rat].filter(Boolean).join(' · '), undefined,
      zte ? {name:carrier, suffix:rat, wfc:telemetry.wifiCalling} : undefined],
    ...(mainSIM ? [['驻网状态', mainSIM.simState === 'ABSENT' ? '未插卡' : simRegistration(mainSIM)]] : []),
    ...(radio.registrationError ? [['驻网诊断', radio.registrationError]] : []),
    ...(recovery ? [
      ['5G 自动回切', [recoveryStatus, nextRecovery && '下次 ' + nextRecovery].filter(Boolean).join(' · ')],
      ['回切成效', [recovery.attempts + ' 次尝试', recovery.successes + ' 次成功', recoveryResult].filter(Boolean).join(' · ')],
    ] : []),
    ['PLMN', cell.mcc && cell.mnc ? cell.mcc + cell.mnc : ''],
    ['小区 ID', cell.id], ['TAC / LAC', cell.area], ['PCI / 扰码', cell.pci], ['ARFCN', cell.channel],
    ['频段', radio.band], ...(radio.bandwidth == null ? [] : [['带宽', radio.bandwidth]]),
    ...signalRows.map(([rat,values]) => [rat + ' RSRP / RSRQ / SINR',
      values.map((value,index) => value == null ? '—' : value + (index === 0 ? ' dBm' : ' dB')).join(' / ')]),
    ...(radio.rssi == null ? [] : [['RSSI', radio.rssi + ' dBm']]),
    ...(radio.cqi == null ? [] : [['CQI', radio.cqi]]), ['QCI / 5QI', radio.qosContexts?.length
      ? radio.qosContexts.map(q => 'CID ' + q.context + ' · ' + q.kind + ' ' + q.value).join('；')
      : (radio.qci || radio['5qi'] ? [radio.qci, radio['5qi']].map(v => v ?? '—').join(' / ') : '读取中')],
    ['检测到的邻区', neighbors.map(item => [item.rat, item.band, item.pci == null ? '' : 'PCI ' + item.pci,
      item.channel == null ? '' : 'ARFCN ' + item.channel, item.rsrp == null ? '' : item.rsrp + ' dBm']
      .filter(Boolean).join(' ')).join(' · ') || (Array.isArray(radio.modemNeighbors) ? '未检测到' : '')],
    ['活动 APN', radio.c_apn], ['蜂窝 IPv4', radio.wan_ipv4], ['蜂窝 IPv6', radio.wan_ipv6],
    ['下载 / 上传速率', radio.dds != null && radio.uds != null ? [radio.dds, radio.uds].map(rate => formatNetworkRate(Number(rate))).join(' / ') : ''],
  ]);
}

async function sample() {
  pollTimer = undefined;
  if (!canSample() || pendingSample) return;
  const controller = new AbortController();
  pendingSample = controller;
  const timeout = setTimeout(() => controller.abort(), 8500);
  const source = panel;
  const overview = source.dataset.mode === 'overview';
  const auth = password;
  try {
    const traffic = source.dataset.mode === 'traffic';
    const indicators = source.dataset.mode === 'indicators';
    const mobile = source.dataset.mode === 'mobile' && zte;
    const wifiCallingSlot = mobile ? app.querySelector('#zte-sim-profiles .advanced-content')?.dataset.wfcSlot : undefined;
    const connection = source.dataset.mode === 'network-status' && zte;
    const response = await nativeFetch(overview ? '/v1/live' : traffic ? '/v1/traffic' : indicators ? '/v1/indicators/scheme' : mobile ? '/v1/mobile/radio' : '/v1/telemetry', {
      method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify({password:auth, wifiCallingSlot, ...(connection ? {connection:true} : {}),
        ...(zte && source.dataset.mode === 'battery' ? {powerSaving:true} : {})}),
      signal: controller.signal,
    });
    if (auth !== password || source !== panel || !canSample()) return;
    checkSession(response);
    if (response.ok) {
      const data = await response.json();
      if (source !== panel) return;
      telemetry = data;
      source.liveReadAt = Date.now();
      if (data.powerSaving) source.querySelector('[data-power-saving-card]')?.applyPowerSaving?.(data.powerSaving);
      render();
    } else {
      if (!source.liveReadAt || Date.now() - source.liveReadAt > 12000) {
        if (overview) liveText(telemetry, '状态查询失败，正在重试');
        markWiFiCallingStale(source);
      }
    }
  } catch {
    if (!source.liveReadAt || Date.now() - source.liveReadAt > 12000) {
      if (overview && source === panel && canSample()) liveText(telemetry, '采样延迟，正在重试');
      markWiFiCallingStale(source);
    }
  } finally {
    clearTimeout(timeout);
    pendingSample = undefined;
    const quick = overview || ['traffic','indicators','mobile','network-status'].includes(source.dataset.mode);
    const usual = quick ? (powerSavingActive ? 10000 : 4000) : 10000;
    const delay = overview && (telemetry?.refreshing || telemetry?.qosRefreshing || telemetry?.countersRefreshing) ? 500
      : source.dataset.mode === 'mobile' && telemetry?.refreshing ? 1200 : usual;
    setSampling(source === panel ? delay : 0);
  }
}

function markWiFiCallingStale(source) {
  if (!zte || source !== panel || !canSample()) return;
  if (source.dataset.mode === 'mobile') app.querySelector('#zte-sim-profiles .advanced-content')?.markWiFiCallingStale?.();
  if (source.dataset.mode === 'overview' || source.dataset.mode === 'mobile') {
    for (const badge of source.querySelectorAll('.zte-wfc-badge')) {
      if (badge.title === '实时状态读取中') continue;
      badge.dataset.state = 'waiting';
      badge.title = '实时状态读取中';
      badge.setAttribute('aria-label', badge.title);
      delete badge.parentElement.dataset.wfcOperator;
    }
  }
}

function canSample() {
  return !!(panel?.isConnected && monitoredModes.has(panel.dataset.mode) && password && !document.hidden);
}

function formatNegotiatedRate(kbps) {
  if (!Number.isFinite(kbps) || kbps < 0) return '';
  if (kbps > 0 && kbps < 0.001) return '<1 bps';
  const [value, unit] = kbps >= 1e6 ? [kbps / 1e6, 'Gbps']
    : kbps >= 1e3 ? [kbps / 1e3, 'Mbps']
    : kbps >= 1 ? [kbps, 'kbps'] : [kbps * 1e3, 'bps'];
  return value.toLocaleString('zh-CN', {maximumFractionDigits:3}) + ' ' + unit;
}

function formatNetworkRate(rate) {
  if (!Number.isFinite(rate) || rate < 0) return '—';
  // Modem and traffic measurements use decimal kilobits per second.
  const bytesPerSecond = rate * 125;
  const [value, unit] = bytesPerSecond >= 1e9 ? [bytesPerSecond / 1e9, 'GB/s']
    : bytesPerSecond >= 1e6 ? [bytesPerSecond / 1e6, 'MB/s']
    : bytesPerSecond >= 1e3 ? [bytesPerSecond / 1e3, 'KB/s'] : [bytesPerSecond, 'B/s'];
  return Number(value.toFixed(2)) + ' ' + unit;
}

function renderNetworkRates(source, rates = {}) {
  const speeds = source.querySelector('[data-live-card="traffic"] .zte-rate-grid');
  for (const key of ['download', 'upload']) {
    const reading = speeds.querySelector('[data-reading="' + key + '"]');
    const formatted = formatNetworkRate(rates[key]);
    const [digits, unit = ''] = formatted.split(' ');
    setText(reading.firstElementChild, digits);
    setText(reading.lastElementChild, unit ? ' ' + unit : '');
    if (reading.title !== formatted) reading.title = formatted;
  }
  if (zte) {
    const detail = rates.intervalMs > 0 ? (rates.intervalMs / 1000).toFixed(1) + ' 秒平均 · ' + rates.interfaces.join('、') : '等待上联网卡采样';
    const title = '打开网络设置与测速 · ' + detail;
    if (speeds.title !== title) speeds.title = title;
  }
}

function canSampleRates() {
  return zte && canSample() && panel.dataset.mode === 'overview';
}

function setRateSampling(delay = 0) {
  if (!canSampleRates()) {
    clearTimeout(rateTimer);
    rateTimer = undefined;
    pendingRate?.abort();
    if (zte && panel?.isConnected && panel.dataset.mode === 'overview') renderNetworkRates(panel);
  } else if (rateTimer === undefined && !pendingRate) {
    rateTimer = setTimeout(sampleRates, delay);
  }
}

async function sampleRates() {
  rateTimer = undefined;
  if (!canSampleRates() || pendingRate) return;
  const source = panel;
  const controller = new AbortController();
  pendingRate = controller;
  const timeout = setTimeout(() => controller.abort(), 2000);
  try {
    const response = await nativeFetch('/v1/live/rates', {
      method:'POST', headers:{'Content-Type':'application/json'}, body:JSON.stringify({password}), signal:controller.signal,
    });
    checkSession(response);
    const rates = response.ok ? await response.json() : undefined;
    if (rates) source.liveRatesAt = Date.now();
    if (source === panel && canSampleRates() && (rates || Date.now() - (source.liveRatesAt || 0) > 4500)) renderNetworkRates(source, rates);
  } catch {
    if (source === panel && canSampleRates() && Date.now() - (source.liveRatesAt || 0) > 4500) renderNetworkRates(source);
  } finally {
    clearTimeout(timeout);
    pendingRate = undefined;
    setRateSampling(source === panel ? 1000 : 0);
  }
}

function setSampling(delay = 0) {
  setRateSampling();
  if (!canSample()) {
    clearTimeout(pollTimer);
    pollTimer = undefined;
    pendingSample?.abort();
  } else if (pollTimer === undefined && !pendingSample) {
    pollTimer = setTimeout(sample,delay);
  }
}

const pausedPolls = new Map();

function pollVisible(node) {
  return node.isConnected && !document.hidden && !node.closest('[hidden], details:not([open])');
}

function canPoll(node, resume) {
  if (!node.isConnected) return false;
  if (pollVisible(node)) return true;
  pausedPolls.set(node, resume);
  return false;
}

function resumeVisiblePolls() {
  if (document.hidden) return;
  for (const [node, resume] of pausedPolls) {
    if (node.isConnected && !pollVisible(node)) continue;
    pausedPolls.delete(node);
    if (node.isConnected) void resume();
  }
}

const dataRefreshers = new WeakMap();
const deferredRefreshes = new Map();

function refreshScope(node) {
  return node.closest('form, .zte-device-workspace-section, .zte-wfc-card, .panel') || node;
}

let activeESIMNotificationDialog;

function refreshBlocked(node) {
  const scope = refreshScope(node);
  return editorActive(scope) || Boolean(pendingConfirm && scope.contains(pendingConfirm.returnFocus)) ||
    Boolean(activeESIMNotificationDialog && scope.contains(activeESIMNotificationDialog.returnFocus)) ||
    Boolean(scope.querySelector('button[data-busy-html], .zte-save-result[data-state="pending"]'));
}

function deferRefresh(node, background = false) {
  if (deferredRefreshes.get(node) !== false) deferredRefreshes.set(node, background);
}

function resumeDeferredRefreshes() {
  for (const [node, background] of deferredRefreshes) {
    if (node.isConnected && (document.hidden || refreshBlocked(node))) continue;
    deferredRefreshes.delete(node);
    if (node.isConnected && !node.closest('[hidden]')) void dataRefreshers.get(node)?.(background);
  }
}

// The first read fills the card. Once it succeeds, background updates use only
// the live reader, while manual refresh can still reload the full configuration.
function registerRefresh(node, read, live) {
  node.dataset.refreshData = '';
  let initialized = false;
  let pending;
  const refresh = (background = false) => {
    const task = background === true && initialized ? live : read;
    if (!task) return Promise.resolve();
    deferredRefreshes.delete(node);
    if (pending && task === read && pending.task !== read) {
      return pending.promise.then(() => refresh(background), () => refresh(background));
    }
    if (!pending) {
      const promise = Promise.resolve().then(task).then(result => {
        if (task === read && result !== false) initialized = true;
        return result;
      }).finally(() => { pending = undefined; });
      pending = {task, promise};
    }
    return pending.promise;
  };
  dataRefreshers.set(node, refresh);
  return refresh;
}

function refreshPageData(page, {background = false, header = true} = {}) {
  for (const node of page.querySelectorAll('[data-refresh-data]')) {
    if (node.closest('[hidden]') || background && !pollVisible(node)) continue;
    if (refreshBlocked(node)) deferRefresh(node, background);
    else void dataRefreshers.get(node)?.(background);
  }
  if (canSample() && !pendingSample) {
    clearTimeout(pollTimer);
    pollTimer = undefined;
    setSampling();
  }
  if (canSampleRates() && !pendingRate) {
    clearTimeout(rateTimer);
    rateTimer = undefined;
    setRateSampling();
  }
  if (header) queueHeader(0);
}

function readCard(node, path, apply, output, fields = {}, applyLive) {
  let retries = 0, retryTimer, loaded = false;
  const load = async background => {
    clearTimeout(retryTimer);
    let data;
    try {
      data = await (await post(path, background ? {...fields, statusOnly:true} : fields)).json();
    } catch (error) {
      if (!node.isConnected) return false;
      const transient = error.status >= 500 || error.name === 'TypeError' || error.name === 'TimeoutError' ||
        /无法访问中兴原厂管理接口/.test(error.message);
      if (transient && password && retries < 2) {
        retries++;
        if (!loaded) setText(output, '状态读取暂缓，正在重试');
        const retry = () => {
          if (canPoll(node, retry)) void read(background);
        };
        retryTimer = setTimeout(retry, 1500 * retries);
      } else {
        retries = 0;
        if (!background || !loaded) setText(output, error.message);
      }
      return false;
    }
    retries = 0;
    if (!node.isConnected) return false;
    if (!background && refreshBlocked(node)) {
      deferRefresh(node, background);
      return false;
    }
    try {
      if (background) applyLive(data);
      else {
        apply(data);
        loaded = data.partial !== true && data.stale !== true && data.refreshing !== true;
      }
      return loaded;
    } catch (error) {
      if (!background || !loaded) setText(output, error.message);
      return false;
    }
  };
  const read = registerRefresh(node, () => load(false), applyLive ? () => load(true) : undefined);
  void read();
  return read;
}

function mountZTEWiredADB(page) {
  const input = page.querySelector('#adb-usb');
  const row = input?.closest('label');
  if (!row || row.dataset.wiredAdb) return;
  row.dataset.wiredAdb = 'true';
  setText(row.firstElementChild, '有线 ADB');
  input.setAttribute('role', 'switch');
  const status = document.createElement('output');
  status.className = 'field-note';
  status.setAttribute('aria-live', 'polite');
  row.after(status);
  readCard(status, 'adbd', state => {
    setText(status, state.usb
      ? (state.usbActive ? '有线调试已生效' : '等待 USB 数据接口') + ' · 重启后自动开启'
      : (state.usbActive ? '有线调试正在关闭' : '有线调试已关闭'));
  }, status);
}

function syncSettingsPage(page, name) {
  if (page.querySelector('#wifi-password')) {
    page.dataset.zteSettings = 'wifi';
    return;
  }
  const tabs = page.querySelector(':scope > .segmented');
  const system = tabs?.querySelector('[data-action="adv:group:系统工具"]');
  if (!system || (name && name !== 'network-settings')) {
    delete page.dataset.zteSettings;
    return;
  }
  const network = name === 'network-settings';
  page.dataset.zteSettings = network ? 'network' : 'device';
  // Keep the native LAN editor mounted so its existing form and readback still work.
  const target = network ? tabs.querySelector('[data-action="adv:group:局域网"]') : system;
  if (target && !target.classList.contains('active')) {
    target.click();
  }
  tabs.hidden = true;
  let panels = page.querySelector(':scope > .zte-network-settings-panels');
  if (network && !panels) {
    panels = document.createElement('div');
    panels.className = 'zte-module-layout zte-network-settings-panels';
    panels.append(networkTuningPanel(), dnsSettingsPanel(), firewallPanel(), speedPanel());
    if (zte) panels.append(sideStorePanel());
    page.append(panels);
  }
  if (panels) panels.hidden = !network;
  const heading = app.querySelector('.page-heading h1');
  const title = network ? modules[name].title : '设备设置';
  if (heading && heading.textContent !== title) heading.textContent = title;
}

const adminTabs = new Map();

function syncAdminControls() {
  const refresh = app.querySelector('.page-heading button.refresh');
  if (refresh && !refresh.querySelector('.zte-refresh-label')) {
    const label = document.createElement('span');
    label.className = 'zte-refresh-label';
    label.textContent = '刷新';
    refresh.append(label);
  }
  if (refresh && !refresh.parentElement.querySelector(':scope > .zte-page-more')) {
    const more = document.createElement('button');
    more.className = 'zte-page-more';
    more.type = 'button';
    more.setAttribute('aria-haspopup', 'dialog');
    more.setAttribute('aria-controls', 'zte-more-menu');
    more.innerHTML = glyph('menu-grid') + '<span>更多</span>';
    more.addEventListener('click', showMoreMenu);
    refresh.before(more);
  }
  const actions = 'button:is([data-action], .button, .text-button, [type="submit"]):not([data-action-tone], .nav-item, .segment, .select-trigger, .choice-option, .refresh, .password-eye, .close-button, .zte-dialog-close, [role="switch"])';
  for (const button of app.querySelectorAll(actions)) {
    if (button.closest('.page-heading, .header-actions, .segmented, .zte-band-choices, .zte-at-quick, .zte-dial-keys')) continue;
    const tone = actionTone(button.textContent.trim()) ||
      actionTone(button.getAttribute('aria-label')?.trim() || '') || actionTone(button.title.trim());
    if (tone) button.dataset.actionTone = tone;
  }
  const groups = new Set(app.querySelectorAll('.segmented, .sms-filters'));
  for (const [group, disconnect] of adminTabs) {
    if (groups.has(group)) continue;
    disconnect();
    adminTabs.delete(group);
  }
  for (const group of groups) {
    if (adminTabs.has(group)) continue;
    const position = () => {
      const active = group.querySelector(':scope > .segment:is(.active, [aria-pressed="true"], [aria-selected="true"])');
      group.style.setProperty('--tab-slider-left', (active?.offsetLeft || 0) + 'px');
      group.style.setProperty('--tab-slider-width', (active?.offsetWidth || 0) + 'px');
    };
    const changes = new MutationObserver(position);
    changes.observe(group, {subtree:true, childList:true, attributes:true,
      attributeFilter:['class', 'hidden', 'aria-pressed', 'aria-selected']});
    const sizes = new ResizeObserver(position);
    sizes.observe(group);
    adminTabs.set(group, () => {changes.disconnect(); sizes.disconnect();});
    position();
  }
}

function sync() {
  if (password === sessionMarker && !signingOut) rememberSession();
  barkForm();
  groupNavigation();
  renderHeader();
  syncBottomNotice();
  if (!headerTimer && !headerRequest) queueHeader(headerStatus ? 30000 : 0);
  const page = app.querySelector('#page-content');
  if (page) {
    const route = moduleLocation();
    const selected = route.name;
    syncSettingsPage(page, selected);
    // Normalize status labels returned by the settings renderer.
    for (const note of page.querySelectorAll('.advanced-content .field-note, .advanced-content .inline-empty, .advanced-content option:disabled, .details .list-row strong')) {
      if (note.childElementCount) continue;
      const text = note.textContent.trim();
      if (/^(设备未返回(此项当前配置|当前状态|当前值)?([，。].*)?|当前未读取到可选频段，请刷新此页重试。)$/.test(text)) setText(note,'读取中');
    }
    for (const details of page.querySelectorAll('.sms-card > details[id^="message-"]')) syncSMSCard(details);
    if (page.querySelector('form[data-submit="save-forward"]')) mountNotifications(page);
    mountATPresets(page);
    mountClientEditors(page);
    mountWifiUplink(page);
    mountWifiShare(page);
    if (document.documentElement.dataset.deviceFirmware === 'zte-u30air') {
      mountZTEWiredADB(page);
      mountZTESMS(page);
      mountZTESMSParameters(page);
      mountZTEUSSD(page);
      bindZTEWiFiForm(page);
      mountZTENFC(page);
      if (page.zteWiFiDetails) mountZTEWiFiDetails(page, page.zteWiFiDetails);
      mountZTEAccessControl(page);
      mountZTERepeater(page);
      if (page.querySelector('#advanced-mobile') && selected !== 'traffic') {
        page.querySelector('#advanced-radio-info')?.remove();
        mountZTEMobileSettings(page);
      }
      if (selected === 'network-settings') {
        page.querySelector('#zte-ota-protection')?.remove();
        page.querySelector('#zte-reboot-schedule')?.remove();
        page.querySelector('#zte-reboot-history')?.remove();
      } else {
        mountZTEDeviceSettings(page);
      }
    }
    mountVoLTE(page);
    syncChannel(page);
    if (document.documentElement.dataset.deviceFirmware === 'zte-u30air') applyZTEControlLimits(page);
    const overview = page.hasAttribute('data-zte-overview');
    const nativeMobile = page.querySelector(':scope > .advanced-stack > #advanced-mobile, :scope > #zte-device-monitor[data-mode="mobile"] > .advanced-stack > #advanced-mobile');
    const base = selected ? modulePage(selected, route.view) : '';
    const mode = overview && (!base || base === 'overview') ? selected || 'overview'
      : nativeMobile && selected === 'traffic' ? 'traffic'
      : nativeMobile && selected === 'network-status' && base === 'network' ? 'mobile' : '';
    if (mode && (!['hosts', 'calls', 'external', 'zte-file-sharing', 'zte-extensions'].includes(mode) || password)) {
      if (mode === 'traffic') {
        if (zte && page.querySelector('#advanced-traffic')) mountZTETrafficLimits(page);
      }
      const current = page.querySelector('#zte-device-monitor');
      if (!current || current.dataset.mode !== mode) {
        clearTimeout(pollTimer);
        pollTimer = undefined;
        pendingSample?.abort();
        if (current) {
          for (const [node, placeholder] of current.moves) placeholder.replaceWith(node);
          current.remove();
        }
        const details = page.querySelector(':scope > .details.panel');
        if (details) details.hidden = mode !== 'network-status';
        telemetry = undefined;
        panel = mount(page, mode);
      }
      if (mode === 'zte-extensions') panel.selectExtension(route.view);
      const heading = app.querySelector('.page-heading h1');
      const title = mode === 'mobile' ? modules['network-status'].title : modules[mode]?.title || '设备总览';
      if (heading && heading.textContent !== title) heading.textContent = title;
      if (zte && mode === 'mobile' && heading && !heading.querySelector('[data-glyph="sim"]')) {
        heading.insertAdjacentHTML('afterbegin', glyph('sim'));
      }
      render();
    }
  }
  if (panel && !panel.isConnected) {
    panel = undefined;
    telemetry = undefined;
  }
  refreshSymbols();
  syncAdminControls();
  if (deferredRefreshes.size) resumeDeferredRefreshes();
  if (pausedPolls.size) resumeVisiblePolls();
  setSampling();
}

function scheduleSync() {
  if (syncQueued) return;
  syncQueued = true;
  queueMicrotask(() => {
    syncQueued = false;
    sync();
  });
}

function field(label, input) {
  const wrapper = document.createElement('label');
  wrapper.className = 'field';
  const caption = document.createElement('span');
  caption.textContent = label;
  wrapper.append(caption, input);
  return wrapper;
}

function mountNotifications(page) {
  if (!password || page.querySelector('#zte-notifications')) return;
  const block = document.createElement('section');
  block.className = 'panel form-panel';
  block.id = 'zte-notifications';
  const blockTitle = document.createElement('h2');
  blockTitle.textContent = 'Bark 通知';
  const grid = document.createElement('div');
  grid.className = 'zte-notification-grid';
  const card = document.createElement('section');
  const control = document.createElement('input');
  control.type = 'checkbox';
  control.disabled = true;
  const row = switchRow('短信转发（本机及扩展设备）', control);
  const output = document.createElement('output');
  output.setAttribute('aria-live', 'polite');
  let smsSaving = false;
  const update = (enabled) => {
    control.checked = enabled;
    const original = page.querySelector('#enabled');
    if (original) original.checked = enabled;
  };
  control.addEventListener('change', async () => {
    smsSaving = true;
    const proposed = control.checked;
    control.disabled = true;
    try {
      const result = await (await post('sms/forwarding', { enabled: proposed })).json();
      update(result.enabled);
      output.textContent = result.enabled ? '短信转发已开启' : '短信转发已关闭';
    } catch (error) {
      update(!proposed);
      output.textContent = error.message;
    } finally {
      smsSaving = false;
      control.disabled = false;
    }
  });
  card.append(row, output);
  const calls = document.createElement('section');
  const callControl = document.createElement('input');
  callControl.type = 'checkbox';
  callControl.disabled = true;
  const callStatus = document.createElement('output');
  callStatus.setAttribute('aria-live', 'polite');
  let callSaving = false;
  const showCalls = (data, update = false) => {
    callControl.checked = data.enabled;
    callControl.disabled = !data.configured;
    callStatus.textContent = data.error || (!data.configured ? '请先保存 Bark 地址'
      : data.enabled ? (update ? '来电通知已开启' : '响铃与未接分别通知') : (update ? '来电通知已关闭' : ''));
  };
  callControl.addEventListener('change', async () => {
    callSaving = true;
    const proposed = callControl.checked;
    callControl.disabled = true;
    try {
      showCalls(await (await post('calls/alerts', { enabled: proposed })).json(), true);
    } catch (error) {
      callControl.checked = !proposed;
      callControl.disabled = false;
      callStatus.textContent = error.message;
    } finally { callSaving = false; }
  });
  readCard(calls, 'calls/alerts', data => { if (!callSaving) showCalls(data); }, callStatus);
  calls.append(switchRow('来电通知', callControl), callStatus);
  const arrivals = document.createElement('section');
  const arrivalControl = document.createElement('input');
  arrivalControl.type = 'checkbox';
  arrivalControl.disabled = true;
  const arrivalStatus = document.createElement('output');
  arrivalStatus.setAttribute('aria-live', 'polite');
  let arrivalSaving = false;
  let lastArrival = {};
  const showArrivals = data => {
    lastArrival = {...lastArrival, ...data};
    arrivalControl.checked = data.enabled;
    arrivalControl.disabled = !data.configured;
    arrivalStatus.textContent = !data.configured ? '请先保存 Bark 地址' :
      data.enabled ? [lastArrival.error || '设备接入热点时通知',
        lastArrival.lastSent ? '最近发送 ' + new Date(lastArrival.lastSent).toLocaleString('zh-CN') : ''].filter(Boolean).join(' · ') : '设备接入通知已关闭';
  };
  arrivalControl.addEventListener('change', async () => {
    arrivalSaving = true;
    const enabled = arrivalControl.checked;
    arrivalControl.disabled = true;
    try {
      showArrivals(await (await post('devices/alerts', {enabled})).json());
    } catch (error) {
      arrivalControl.checked = !enabled;
      arrivalControl.disabled = false;
      arrivalStatus.textContent = error.message;
    } finally { arrivalSaving = false; }
  });
  block.refreshArrivalBark = configured => showArrivals({enabled:arrivalControl.checked, configured});
  readCard(arrivals, 'devices/alerts', data => { if (!arrivalSaving) showArrivals(data); }, arrivalStatus);
  arrivals.append(switchRow('设备接入通知', arrivalControl), arrivalStatus);
  const batteryLink = actionButton('电量通知');
  batteryLink.dataset.jump = 'battery';
  const barkCheck = document.createElement('section');
  barkCheck.className = 'zte-bark-check';
  const barkButton = actionButton('测试推送');
  const barkFeedback = document.createElement('output');
  barkFeedback.setAttribute('aria-live', 'polite');
  const barkQueue = document.createElement('output');
  barkCheck.append(barkButton, barkFeedback, barkQueue);
  const showBarkQueue = data => {
    const stamp = at => new Date(at).toLocaleString('zh-CN');
    setText(barkQueue, [data.smsQueued ? '扩展短信待发 ' + data.smsQueued : '',
      data.callQueued ? '扩展来电待发 ' + data.callQueued : '',
      data.smsError ? '扩展短信 · ' + data.smsError : data.lastSMS ? 'Bark 最近确认短信 ' + stamp(data.lastSMS) : '',
      data.callError ? '扩展来电 · ' + data.callError : data.lastCall ? 'Bark 最近确认来电 ' + stamp(data.lastCall) : ''].filter(Boolean).join(' · '));
  };
  readCard(barkCheck, 'notifications/bark', showBarkQueue, barkQueue, {}, showBarkQueue);
  barkButton.addEventListener('click', async () => {
    barkButton.disabled = true;
    showSaveResult(barkFeedback, 'pending', '', '测试');
    try {
      showBarkQueue(await (await post('notifications/bark', {test:true})).json());
      showSaveResult(barkFeedback, 'success', 'Bark 服务器已确认，请查看手机通知', '测试');
    } catch (error) {
      showSaveResult(barkFeedback, 'error', error, '测试');
    } finally {
      barkButton.disabled = false;
    }
  });
  const temperature = (label, key, deviceKey) => {
    const item = document.createElement('section');
    const input = document.createElement('input');
    input.type = 'checkbox';
    input.setAttribute('role', 'switch');
    input.disabled = true;
    const feedback = document.createElement('output');
    feedback.setAttribute('aria-live', 'polite');
    item.append(switchRow(label, input), feedback);
    let saving = false, revision = 0;
    const apply = data => {
      const {enabled, configured, high, critical, lastSent, error} = data[deviceKey];
      input.checked = enabled;
      const state = !enabled ? '已关闭' : !configured ? '等待配置 Bark' :
        error || (lastSent ? '最近发送 ' + new Date(lastSent).toLocaleString('zh-CN') : '已开启');
      setText(feedback, `${high} °C 高温 / ${critical} °C 临界 · ${state}`);
    };
    const refresh = registerRefresh(item, async () => {
      const requested = revision;
      try {
        const data = await (await post('temperature/alerts')).json();
        if (!item.isConnected || saving || requested !== revision) return;
        apply(data);
        input.disabled = false;
      } catch (error) {
        if (!saving && requested === revision) setText(feedback, error.message);
      }
    });
    input.addEventListener('change', async () => {
      const enabled = input.checked;
      revision++;
      saving = input.disabled = true;
      try {
        apply(await (await post('temperature/alerts', {[key]:enabled})).json());
      } catch (error) {
        input.checked = !enabled;
        setText(feedback, error.message);
      } finally {
        saving = input.disabled = false;
      }
    });
    void refresh();
    return item;
  };
  grid.append(card, calls, arrivals, temperature('CPU 温度通知', 'cpu', 'cpuTemperature'),
    temperature('电池温度通知', 'battery', 'temperature'), batteryLink, barkCheck);
  block.append(blockTitle,grid);
  page.prepend(block);
  readCard(card, 'sms/forwarding', data => {
    if (smsSaving) return;
    update(data.enabled);
    control.disabled = false;
  }, output);
}

function switchRow(title, input) {
  const row = document.createElement('div');
  row.className = 'zte-switch-row';
  const heading = document.createElement('h3');
  heading.textContent = title;
  const toggle = document.createElement('label');
  toggle.className = 'switch';
  input.setAttribute('aria-label',title);
  toggle.append(input,document.createElement('span'));
  row.append(heading,toggle);
  return row;
}

const callStateLabel = {
  dialing:'拨号中', alerting:'对方振铃', active:'通话中',
  held:'通话保持', incoming:'有来电', offhook:'通话进行中', ending:'正在挂断',
};

function communicationSource(record) {
  return record.source === 'external' ? record.deviceName || '扩展设备' : '主设备';
}

function communicationTabs(source, device, select) {
  const row = document.createElement('nav');
  row.className = 'segmented zte-line-tabs';
  row.setAttribute('aria-label', '按设备查看');
  let devices = [];
  function render() {
    const selected = devices.find(item => item.id === device || item.usbId === device);
    const names = new Map();
    for (const item of devices) names.set(item.name, (names.get(item.name) || 0) + 1);
    const duplicate = new Map();
    const lines = [{source:'all', device:'', label:'全部设备'}, {source:'internal', device:'', label:'主设备'}];
    for (const item of devices) {
      const index = (duplicate.get(item.name) || 0) + 1;
      duplicate.set(item.name, index);
      const label = names.get(item.name) > 1 ? item.name + ' · ' + (item.port || index) : item.name;
      lines.push({source:'external', device:item.id, label});
    }
    if (source === 'external' && device && !selected) lines.push({source,device,label:'扩展设备'});
    syncList(row, lines, item => item.source + ':' + item.device, () => {
      const button = actionButton('');
      button.className = 'segment';
      button.addEventListener('click', () => {
        if (button.getAttribute('aria-pressed') === 'true') return;
        ({source,device} = button.line);
        render();
        select(source, device);
      });
      return button;
    }, (button, line) => {
      button.line = line;
      button.dataset.line = line.source;
      button.dataset.device = line.device;
      const active = line.source === source && line.device === (selected?.id || device);
      button.classList.toggle('active', active);
      button.setAttribute('aria-pressed', String(active));
      setText(button, line.label);
    });
  }
  render();
  const read = registerRefresh(row, async () => {
    try {
      const data = await (await post('comms/devices')).json();
      if (!row.isConnected) return;
      devices = data.devices || [];
      render();
    } catch { /* Keep the last available device tabs. */ }
  });
  void read();
  return row;
}

function extensionChoices(select) {
  let revision = 0;
  return async (preferred='',chooseExternal=false)=>{
    const request = ++revision;
    const options = [['','主设备']];
    let devices=[];
    try {devices=(await (await post('external/usb')).json()).devices || [];} catch {}
    if (request !== revision) return devices;
    const names = devices.map(dev => dev.name || dev.product || '扩展设备');
    for (const [index,dev] of devices.entries()) {
      const name=names[index];
      const label=names.indexOf(name) !== names.lastIndexOf(name) && dev.port ? name + ' · ' + dev.port : name;
      options.push([dev.id,label]);
    }
    options.push(['external',devices.length?'请选择扩展设备':'扩展设备（未连接）']);
    const matching=devices.find(dev=>preferred && (dev.id===preferred || dev.deviceKey===preferred));
    select.replaceChildren(...options.map(([value,label])=>new Option(label,value)));
    const direct=matching?.id || '';
    select.value=direct || (chooseExternal ? (!preferred && devices.length===1 ? devices[0].id : 'external') : '');
    syncPickers.get(select)?.();
    return devices;
  };
}

function phoneDialog(onChange) {
  const dialog = document.createElement('dialog');
  dialog.className = 'zte-phone-dialog';
  dialog.setAttribute('aria-labelledby', 'zte-phone-heading');
  const header = document.createElement('header');
  const title = document.createElement('h2');
  title.id = 'zte-phone-heading';
  title.tabIndex = -1;
  title.autofocus = true;
  title.className = 'zte-phone-heading';
  header.append(title, dialogCloseButton(dialog, '关闭弹窗'));

  const form = document.createElement('form');
  const line = document.createElement('select');
  const loadLines=extensionChoices(line);
  const linePicker = themedSelect(line, '拨号线路');
  const lineButton = linePicker.querySelector('.select-trigger');
  const countryCode = document.createElement('input');
  countryCode.type = 'tel';
  countryCode.inputMode = 'tel';
  countryCode.autocomplete = 'off';
  countryCode.maxLength = 4;
  countryCode.pattern = '[+]?[1-9][0-9]{0,2}';
  countryCode.placeholder = '+86';
  countryCode.title = '输入 1 至 3 位国际区号，本地拨号留空';
  const input = document.createElement('input');
  input.type = 'tel';
  input.inputMode = 'tel';
  input.maxLength = 40;
  input.required = true;
  input.autocomplete = 'off';
  input.placeholder = '输入号码';
  input.title = '本地号码或以 + 开头的完整国际号码';
  const destination = document.createElement('div');
  destination.className = 'zte-phone-number-fields';
  destination.append(field('区号（选填）', countryCode), field('电话号码', input));
  const keys = document.createElement('div');
  keys.className = 'zte-dial-keys';
  for (const key of ['1','2','3','4','5','6','7','8','9','+','0','⌫']) {
    const button = actionButton(key);
    if (key === '⌫') button.setAttribute('aria-label', '删除一位');
    button.addEventListener('click', () => {
      const start = input.selectionStart ?? input.value.length;
      const end = input.selectionEnd ?? start;
      if (key === '⌫') {
        input.setRangeText('', start === end ? Math.max(0,start-1) : start, end, 'end');
      } else if (input.value.length - (end-start) < input.maxLength) {
        input.setRangeText(key, start, end, 'end');
      }
    });
    keys.append(button);
  }
  const dial = actionButton('拨打');
  dial.className = 'button primary zte-dial-start';
  dial.type = 'submit';
  dial.insertAdjacentHTML('afterbegin', glyph('phone'));
  destination.append(dial);
  form.append(field('拨号线路', linePicker), destination, keys);

  const call = document.createElement('section');
  call.className = 'zte-call-session';
  const identity = document.createElement('div');
  identity.className = 'zte-call-session-identity';
  const number = document.createElement('strong');
  identity.append(number);
  const meta = document.createElement('div');
  meta.className = 'zte-call-session-meta';
  const state = document.createElement('output');
  state.className = 'zte-call-state';
  state.setAttribute('aria-live', 'polite');
  const elapsed = document.createElement('output');
  elapsed.className = 'zte-call-elapsed';
  const deviceLabel = document.createElement('span');
  deviceLabel.className = 'zte-call-line';
  const hang = actionButton('挂断');
  hang.className = 'button zte-call-hangup';
  hang.insertAdjacentHTML('afterbegin', glyph('phone'));
  const again = actionButton('拨号盘');
  again.addEventListener('click', () => openDialer());
  meta.append(deviceLabel, state, elapsed);
  const actions = document.createElement('div');
  actions.className = 'zte-call-session-actions';
  actions.append(hang, again);
  call.append(identity, meta, actions);
  const feedback = document.createElement('output');
  feedback.setAttribute('aria-live', 'polite');
  dialog.append(header, form, call, feedback);

  let timer, tracking = false, submitting = false, stopping = false, reading = false;
  let dialedAt = 0, connectedAt = 0, sawCall = false, idleCount = 0, source = '', device='';
  const open = (calling) => {
    if (calling && openedPicker?.button === lineButton) openedPicker.close();
    title.textContent = calling ? '通话' : '拨号盘';
    dialog.dataset.view = calling ? 'call' : 'dial';
    form.hidden = calling;
    call.hidden = !calling;
    if (!dialog.open) dialog.showModal();
    else if (!document.activeElement?.getClientRects().length) title.focus({preventScroll:true});
  };
  const finish = (message) => {
    tracking = false;
    state.textContent = message;
    state.dataset.callState = 'ended';
    hang.hidden = true;
    again.hidden = false;
    onChange();
  };
  const start = (display, via = '', target='') => {
    source = via;
    device=target;
    dialedAt = Date.now();
    connectedAt = idleCount = 0;
    sawCall = false;
    tracking = true;
    deviceLabel.textContent = source === 'external'
      ? Array.from(line.options).find(option => option.value === device)?.textContent || '扩展设备'
      : '主设备';
    number.textContent = display || '当前通话';
    state.textContent = '正在发起通话';
    state.dataset.callState = 'dialing';
    elapsed.textContent = '';
    feedback.textContent = '';
    hang.hidden = false;
    hang.disabled = true;
    again.hidden = true;
    open(true);
  };
  async function updateCall() {
    if (reading || !tracking || !dialog.open || !canPoll(dialog, updateCall)) return;
    reading = true;
    try {
      const {state:current} = await (await post('calls/status', {source,device})).json();
      if (!tracking || !dialog.open) return;
      const now = Date.now();
      if (current === 'idle') {
        idleCount++;
        if (zte) finish(sawCall ? '通话已结束' : '设备已确认没有进行中的通话');
        else if (sawCall && idleCount >= 2) finish('通话已结束');
        else if (!sawCall && now-dialedAt > 30000) finish('设备未报告正在进行的通话');
      } else {
        idleCount = 0;
        sawCall = true;
        if (current === 'active' && !connectedAt) connectedAt = now;
        const label = callStateLabel[current] || '通话进行中';
        if (state.textContent !== label) state.textContent = label;
        if (state.dataset.callState !== current) state.dataset.callState = current;
      }
      if (connectedAt) {
        const seconds = Math.floor((now-connectedAt)/1000);
        elapsed.textContent = Math.floor(seconds/60) + ':' + String(seconds%60).padStart(2,'0');
      }
      hang.disabled = submitting || stopping;
    } catch {
      if (!stopping) {
        state.textContent = '正在读取通话状态';
        state.dataset.callState = 'unknown';
      }
      hang.disabled = submitting || stopping;
    } finally {
      reading = false;
      clearTimeout(timer);
      if (tracking && dialog.open && canPoll(dialog, updateCall)) timer = setTimeout(updateCall, 1200);
    }
  }
  async function begin(path, fields, display) {
    if (submitting || tracking) return;
    submitting = true;
    start(display, fields.source, fields.device);
    try {
      const result = await (await post(path, fields)).json();
      if (result.number) number.textContent = result.number;
      if (result.task) {sawCall = result.task.seen;device=result.task.device || device;}
      state.textContent = '拨号中';
      dialedAt = Date.now();
      onChange();
    } catch (error) {
      finish(error.message);
    } finally {
      submitting = false;
      hang.disabled = false;
      if (tracking) void updateCall();
    }
  }
  function openDialer() {
    if (tracking) {
      open(true);
      if (!submitting) void updateCall();
      return;
    }
    feedback.textContent = '';
    open(false);
    void loadLines(callSourceView==='external'?callDeviceView:'',callSourceView==='external').then(()=>{
      if (!dialog.open || form.hidden || line.value==='external') return {state:'idle'};
      return post('calls/status',{source:line.value?'external':'internal',device:line.value}).then(r=>r.json());
    }).then(data => {
      if (!dialog.open || form.hidden || data.state === 'idle') return;
      start('', line.value?'external':'internal',line.value);
      sawCall = true;
      hang.disabled = false;
      void updateCall();
    }).catch(() => {});
  }
  form.addEventListener('submit', event => {
    event.preventDefault();
    if (line.value==='external') {
      setText(feedback,'请选择一台在线扩展设备');
      return;
    }
    const digits = input.value.trim();
    const prefix = countryCode.value.trim().replace(/^\+/, '');
    const destination = prefix && !digits.startsWith('+') ? '+' + prefix + ' ' + digits : digits;
    void begin('calls/dial', {number:destination, source:line.value?'external':'internal', device:line.value}, destination);
  });
  hang.addEventListener('click', async () => {
    if (!tracking || stopping || submitting) return;
    stopping = true;
    hang.disabled = true;
    feedback.textContent = '';
    try {
      const result = await (await post('calls/hangup', {force:zte, source,device})).json();
      if (result.ended) {
        finish('通话已结束');
      } else if (result.state === 'idle') {
        finish('设备已空闲');
      } else if (source === 'external') feedback.textContent = '等待扩展设备确认挂断';
      else feedback.textContent = '设备当前未报告可挂断的通话';
    } catch (error) {
      feedback.textContent = error.message;
    } finally {
      stopping = false;
      hang.disabled = false;
    }
  });
  dialog.addEventListener('close', () => {
    if (dialog.open) return;
    clearTimeout(timer);
    if (openedPicker?.button === lineButton) openedPicker.close();
  });
  return {
    dialog, open:openDialer,
    showTask(task) {
      if (!tracking || source !== (task.source || '') || device !== (task.device || '')) start(task.number, task.source, task.device);
      sawCall ||= task.seen;
      state.textContent = callStateLabel[task.state] || '通话进行中';
      state.dataset.callState = task.state;
      hang.disabled = submitting || stopping;
      open(true);
      void updateCall();
    },
    ended(via = '', target='') {
      if (tracking && (via || 'internal') === (source || 'internal') && target===device) finish('通话已结束');
    },
    callback:item => tracking ? openDialer() : void begin('calls/callback', {id:item.id, at:item.at, source:item.source,device:item.device || callDeviceView}, item.number),
  };
}

function lineNoticeSwitch(label,path,target=()=> '') {
  const container=document.createElement('div');
  const input=document.createElement('input');
  input.type='checkbox';
  input.setAttribute('role','switch');
  input.disabled=true;
  const feedback=document.createElement('output');
  feedback.setAttribute('aria-live','polite');
  container.append(switchRow(label,input),feedback);
  let saved=false;
  async function load(fields={}) {
    input.disabled=true;
    try {
      const data=await (await post(path,{source:'external',device:target(),...fields})).json();
      saved=data.enabled===true;
      setText(feedback, Object.hasOwn(fields,'enabled') ? '已保存到外接 SIM' : '');
    } catch(error) {
      setText(feedback,error.message);
    } finally {
      input.checked=saved;
      input.disabled=false;
    }
  }
  input.addEventListener('change',()=>void load({enabled:input.checked}));
  container.readLineSetting=load;
  return container;
}

function callAutomationControls(source = 'internal',device='') {
  const section = document.createElement('section');
  const controls = [
    {label:'接听', field:'autoAnswer', status:'answerStatus', endpoint:'calls/auto-answer'},
    {label:'拒接', field:'autoReject', status:'rejectStatus', endpoint:'calls/auto-reject'},
  ];
  let saved = {}, saving = false;
  const lock = disabled => {
    for (const {input} of controls) input.disabled = disabled;
  };
  const apply = data => {
    saved = data;
    for (const {input, feedback, field, status} of controls) {
      input.checked = saved[field] === true;
      setText(feedback, input.checked ? saved[status] || '' : '');
    }
  };
  for (const setting of controls) {
    const input = setting.input = document.createElement('input');
    input.type = 'checkbox';
    input.setAttribute('role', 'switch');
    input.disabled = true;
    const feedback = setting.feedback = document.createElement('output');
    feedback.className = 'field-note';
    feedback.setAttribute('aria-live', 'polite');
    section.append(switchRow('来电自动' + setting.label, input), feedback);
    input.addEventListener('change', async () => {
      if (saving) return;
      saving = true;
      lock(true);
      try {
        apply(await (await post(setting.endpoint, {enabled:input.checked,source,device})).json());
        setText(feedback, '自动' + setting.label + (input.checked ? '已开启' : '已关闭'));
      } catch (error) {
        apply(saved);
        setText(feedback, error.message);
      } finally {
        saving = false;
        lock(false);
      }
    });
  }
  readCard(section, 'calls/auto-answer', data => {
    if (saving) return;
    apply(data);
    lock(false);
  }, controls[0].feedback,{source,device});
  if (source==='external') {
    const notice=lineNoticeSwitch('扩展来电通知','calls/alerts',()=>device);
    section.append(notice);
    void notice.readLineSetting();
  }
  return section;
}

function callHistoryPanel() {
  const section = document.createElement('section');
  section.className = 'panel zte-call-history';
  section.id = 'zte-call-history';
  const tabs = document.createElement('nav');
  tabs.className = 'segmented zte-call-tabs';
  tabs.setAttribute('aria-label', '通话类型');
  const list = document.createElement('ol');
  list.className = 'zte-call-list';
  const output = document.createElement('output');
  output.setAttribute('aria-live', 'polite');
  const more = actionButton('加载更多');
  more.hidden = true;
  const filters = [['all', '全部'], ['incoming', '来电'], ['missed', '未接'], ['outgoing', '呼出']];
  const tasks = block('通话任务', 'call-tasks');
  tasks.classList.add('zte-call-task-panel');
  const taskRows = tasks.querySelector('.advanced-content');
  const taskList = document.createElement('ol');
  taskList.className = 'zte-call-list zte-call-tasks';
  const taskStatus = document.createElement('output');
  taskStatus.setAttribute('aria-live', 'polite');
  const emergencyHangup = actionButton('挂断电话');
  emergencyHangup.hidden = true;
  emergencyHangup.addEventListener('click', () => void endTask(emergencyHangup));
  const taskFooter = document.createElement('div');
  taskFooter.className = 'zte-call-task-footer';
  const alertStatus = document.createElement('p');
  alertStatus.className = 'field-note';
  taskFooter.append(taskStatus, alertStatus, emergencyHangup);
  let automation = zte ? callAutomationControls(callSourceView === 'external' ? 'external' : 'internal', callDeviceView) : undefined;
  if (automation) taskRows.append(automation);
  taskRows.append(taskList, taskFooter);
  let taskTimer, historyRevision, taskReading = false, taskEnding = false;
  const phone = phoneDialog(() => void loadTasks());
  const launch = actionButton('拨号');
  launch.classList.add('zte-dial-open');
  launch.insertAdjacentHTML('afterbegin', glyph('phone'));
  launch.addEventListener('click', phone.open);
  const toolbar = document.createElement('div');
  toolbar.className = 'zte-call-toolbar';
  toolbar.append(tabs, launch);
  const types = {1:'已接来电', 2:'呼出', 3:'未接来电', 4:'语音留言', 5:'已拒接', 6:'已拦截', 7:'其他设备接听'};
  const formatter = new Intl.DateTimeFormat('zh-CN', {
    year:'numeric', month:'2-digit', day:'2-digit', hour:'2-digit', minute:'2-digit', second:'2-digit', hour12:false,
  });
  let filter = 'all', next = '', busy = false, pages = 1;
  let source = callSourceView;
  tabs.hidden = source !== 'all';
  const lineTabs = communicationTabs(source, callDeviceView, (value, device) => {
    const previousSource = source;
    callSourceView = source = value;
    callDeviceView = device;
    tabs.hidden = source !== 'all';
    if (automation && (source === 'external' || previousSource === 'external')) {
      const replacement = callAutomationControls(source === 'external' ? 'external' : 'internal', device);
      automation.replaceWith(replacement);
      automation = replacement;
    }
    pages = 1;
    next = '';
    records = [];
    list.replaceChildren();
    taskList.replaceChildren();
    setText(alertStatus, '');
    emergencyHangup.hidden = true;
    if (!busy) void load();
    if (!taskReading) void loadTasks();
  });
  let records = [];
  const recordKey = item => [item.source, item.device, item.id, item.at, item.id ? '' : item.number, item.id ? '' : item.type].join(':');
  const createRecord = () => {
    const row = document.createElement('li');
    const info = document.createElement('div');
    const number = document.createElement('strong');
    const time = document.createElement('time');
    info.append(number, time);
    const detail = document.createElement('div');
    const type = document.createElement('span');
    const length = document.createElement('span');
    length.className = 'zte-call-duration';
    detail.append(type, length);
    const actions = document.createElement('div');
    const dial = actionButton('回拨');
    dial.classList.add('zte-callback');
    dial.addEventListener('click', () => phone.callback(row.record));
    actions.append(dial);
    row.append(info, detail, actions);
    return row;
  };
  const updateRecord = (row, item) => {
    row.record = item;
    const [info, detail, actions] = row.children;
    const [number, time] = info.children;
    const [type, length] = detail.children;
    const dial = actions.firstElementChild;
    setText(number, item.number || '未知或隐藏号码');
    const date = new Date(item.at);
    const dated = item.at > 0 && !Number.isNaN(date.valueOf());
    time.dateTime = dated ? date.toISOString() : '';
    setText(time, dated ? formatter.format(date) : '时间未知');
    setText(type, [types[item.type] || '其他通话', item.transport === 'ims' && 'Wi-Fi Calling',
      communicationSource(item)].filter(Boolean).join(' · '));
    type.classList.toggle('zte-call-missed', item.type === 3);
    length.hidden = !(item.duration > 0 || item.type === 1 || item.type === 2);
    const minutes = Math.floor(item.duration / 60);
    setText(length, length.hidden ? '' : item.duration < 0 ? '时长未知' :
      (minutes ? minutes + ' 分 ' : '') + (item.duration % 60) + ' 秒');
    dial.hidden = !item.number;
    dial.setAttribute('aria-label', '回拨 ' + (item.number || ''));
  };
  for (const [value, label] of filters) {
    const button = actionButton(label);
    button.className = 'segment';
    button.dataset.callFilter = value;
    button.addEventListener('click', () => {
      if (busy || filter === value) return;
      filter = value;
      next = '';
      pages = 1;
      void load();
    });
    tabs.append(button);
  }
  async function load(cursor = '') {
    if (busy) return;
    busy = true;
    const requested = source;
    const device=requested==='external'?callDeviceView:'';
    const callFilter = requested === 'all' ? filter : 'all';
    const outdated=()=>source!==requested || requested==='external' && callDeviceView!==device;
    const refresh = app.querySelector('.page-heading .refresh');
    refresh?.setAttribute('aria-busy', 'true');
    for (const button of tabs.children) {
      const active = button.dataset.callFilter === filter;
      button.classList.toggle('active', active);
      button.setAttribute('aria-pressed', String(active));
    }
    more.disabled = true;
    if (!records.length) setText(output, '正在读取通话记录');
    try {
      let data = await (await post('calls/history', {filter:callFilter, cursor, source:requested,device})).json();
      if (!canPoll(section, loadTasks) || outdated()) return;
      const updated = [...data.calls];
      for (let i = 1; !cursor && i < pages && data.next; i++) {
        data = await (await post('calls/history', {filter:callFilter, cursor:data.next, source:requested,device})).json();
        if (!section.isConnected || outdated()) return;
        updated.push(...data.calls);
      }
      records = cursor ? [...records, ...updated] : updated;
      if (cursor) pages++;
      syncList(list, [...new Map(records.map(item => [recordKey(item), item])).values()], recordKey, createRecord, updateRecord);
      next = data.next;
      setText(output, records.length ? '' : '暂无通话记录');
    } catch (error) {
      if (section.isConnected && !outdated()) output.textContent = error.message;
    } finally {
      busy = false;
      more.disabled = false;
      more.hidden = !next;
      refresh?.removeAttribute('aria-busy');
      if (section.isConnected && outdated()) void load();
    }
  }
  more.addEventListener('click', () => void load(next));
  section.append(lineTabs,tasks,toolbar,list,output,more,phone.dialog);
  void registerRefresh(section, () => load())();
  void registerRefresh(tasks, loadTasks)();
  return section;

  async function endTask(button, task = {}, action = 'hangup') {
    if (taskEnding) return;
    taskEnding = button.disabled = true;
    taskStatus.textContent = '正在请求' + {hangup:'挂断',answer:'接听',reject:'拒接'}[action];
    try {
      const result = await (await post(action === 'hangup' ? 'calls/hangup' : 'calls/external-action',
        {force:zte, source:task.source,device:task.device,action})).json();
      if (result.state === 'idle') {
        phone.ended(task.source,task.device);
        taskStatus.textContent = '设备已确认空闲';
      } else if (result.message) setText(taskStatus, result.message);
      void loadTasks();
      void load();
    } catch (error) { taskStatus.textContent = error.message; }
    finally { taskEnding = button.disabled = false; }
  }

  async function loadTasks() {
    if (taskReading) return;
    clearTimeout(taskTimer);
    if (!canPoll(section, loadTasks)) return;
    taskReading = true;
    const requested = source;
    const device=requested==='external'?callDeviceView:'';
    const outdated=()=>source!==requested || requested==='external' && callDeviceView!==device;
    let next = 4000;
    try {
      const view = await (await post('calls/tasks', {source:requested,device})).json();
      if (!section.isConnected || outdated()) return;
      if (!busy && typeof view.historyRevision === 'string' && view.historyRevision !== historyRevision) {
        if (historyRevision !== undefined) void load();
        historyRevision = view.historyRevision;
      }
      emergencyHangup.hidden = !zte || requested === 'external' || view.tasks.length > 0 || view.idleConfirmed === true;
      if (view.tasks.length) next = 1400;
      const status = view.idleConfirmed === true ? '当前没有进行中的通话' : '通话状态暂未确认';
      if (taskEnding) return;
      setText(taskStatus, view.tasks.length ? '' : status);
      syncList(taskList, view.tasks, (task) => [task.source,task.device,task.at,task.number].join(':'), () => {
          const row = document.createElement('li');
          const name = document.createElement('strong');
          const phase = document.createElement('span');
          const info = document.createElement('div');
          info.className = 'zte-call-task-main';
          info.append(name, phase);
          const controls = document.createElement('div');
          controls.className = 'zte-call-task-actions';
          const resume = actionButton('继续通话');
          const hangup = actionButton('挂断');
          const answer = actionButton('接听');
          const reject = actionButton('拒接');
          resume.addEventListener('click', () => phone.showTask(row.task));
          hangup.addEventListener('click', () => void endTask(hangup, row.task));
          answer.addEventListener('click', () => void endTask(answer, row.task, 'answer'));
          reject.addEventListener('click', () => void endTask(reject, row.task, 'reject'));
          controls.append(resume, hangup, answer, reject);
          row.append(info, controls);
          return row;
      }, (row, task) => {
        row.task = task;
        const [name, phase] = row.firstElementChild.children;
        setText(name, task.number || '未知或隐藏号码');
        const ims = task.transport === 'ims';
        setText(phase, [callStateLabel[task.state] || '通话进行中', ims && 'Wi-Fi Calling',
          communicationSource(task)].filter(Boolean).join(' · '));
        const incoming = (ims || task.source === 'external') && task.state === 'incoming';
        const [resume, hangup, answer, reject] = row.lastElementChild.children;
        resume.hidden = hangup.hidden = incoming;
        answer.hidden = reject.hidden = !incoming || ims;
      });
      try {
        const alerts = await (await post('calls/alerts',{source:requested,device})).json();
        if (!section.isConnected || outdated()) return;
        const last = alerts.lastMissedSent ? '最近未接通知 ' + formatter.format(new Date(alerts.lastMissedSent)) : '';
        setText(alertStatus, [!alerts.enabled ? '来电通知已关闭' : !alerts.configured ? '请先配置 Bark' : '来电通知已开启', last,
          alerts.queued ? alerts.queued + ' 条待推送' : '', alerts.error].filter(Boolean).join(' · '));
      } catch (error) {
        if (section.isConnected && !outdated()) setText(alertStatus, error.message);
      }
    } catch (error) {
      if (section.isConnected && !outdated()) {
        setText(taskStatus, error.message);
        emergencyHangup.hidden = !zte || taskList.childElementCount > 0;
      }
    } finally {
      taskReading = false;
      if (canPoll(section, loadTasks)) taskTimer = setTimeout(loadTasks, outdated()?0:next);
    }
  }
}

function externalUSBPanel() {
  const card = block('扩展设备', 'external-usb');
  card.classList.add('zte-device-manager');
  const content = card.querySelector('.advanced-content');
  const workspace=document.createElement('div');
  workspace.className='zte-device-workspace';
  const rail=document.createElement('aside');
  rail.className='panel zte-device-rail';
  const railTitle=document.createElement('h3');
  railTitle.className='zte-section-title';
  const toggleList = actionButton('设备列表');
  toggleList.className = 'zte-device-list-toggle';
  toggleList.setAttribute('aria-controls', 'zte-device-list-body');
  railTitle.append(toggleList);
  const railBody = document.createElement('div');
  railBody.id = 'zte-device-list-body';
  railBody.className = 'zte-device-list-body';
  railBody.hidden = true;
  try {railBody.hidden = sessionStorage.getItem('zte-device-list-collapsed') !== 'false';} catch {}
  toggleList.setAttribute('aria-expanded', String(!railBody.hidden));
  toggleList.addEventListener('click', () => {
    railBody.hidden = !railBody.hidden;
    toggleList.setAttribute('aria-expanded', String(!railBody.hidden));
    try {sessionStorage.setItem('zte-device-list-collapsed', String(railBody.hidden));} catch {}
  });
  const search=document.createElement('input');
  search.type='search';
  search.placeholder='搜索设备、接口';
  search.setAttribute('aria-label','搜索设备');
  const onlineOnly=document.createElement('input');
  onlineOnly.type='checkbox';
  const filter=document.createElement('label');
  filter.className='zte-device-filter';
  filter.append(onlineOnly,'仅在线');
  const railHeader=document.createElement('header');
  const scan = actionButton('重新扫描');
  const status = document.createElement('output');
  status.setAttribute('aria-live', 'polite');
  status.textContent = '正在读取 USB 状态';
  const scanResult = document.createElement('output');
  scanResult.setAttribute('aria-live', 'polite');
  railHeader.append(railTitle);
  const filters=document.createElement('div');
  filters.className='zte-device-filters';
  const searchField=document.createElement('label');
  searchField.className='field';
  searchField.append(search);
  filters.append(searchField,filter);
  const list = document.createElement('div');
  list.className = 'zte-external-devices';
  const chooser=document.createElement('nav');
  chooser.className='zte-device-choices';
  chooser.setAttribute('aria-label','选择管理设备');
  let selectedPort='';
  try {selectedPort=sessionStorage.getItem('zte-device-workspace') || '';} catch {}
  const noMatches=document.createElement('p');
  noMatches.className='zte-device-empty';
  noMatches.hidden=true;
  function filterDevices() {
    const query=search.value.trim().toLowerCase();
    let matches=0;
    for (const button of chooser.children) {
      button.hidden=(onlineOnly.checked && button.deviceOffline) || !button.deviceSearch.includes(query);
      if (!button.hidden) matches++;
    }
    noMatches.hidden=matches>0;
    setText(noMatches,chooser.children.length?'没有符合条件的设备':'尚未连接扩展设备');
  }
  search.addEventListener('input',filterDevices);
  onlineOnly.addEventListener('change',filterDevices);
  railBody.append(scan,filters,chooser,noMatches,status,scanResult);
  rail.append(railHeader,railBody);
  workspace.append(rail,list);
  content.append(workspace);

  function workspaceViews(entry, items, onSelect) {
    const tabs=document.createElement('nav');
    tabs.className='segmented zte-line-tabs zte-device-workspace-tabs';
    tabs.setAttribute('aria-label','当前设备功能');
    const views=new Map();
    let active='';
    function select(key) {
      if (!views.has(key)) key='overview';
      if (key===active) return;
      active=key;
      for (const [id,{view,button}] of views) {
        view.hidden=id!==key;
        button.setAttribute('aria-pressed',String(id===key));
        button.classList.toggle('active',id===key);
      }
      onSelect?.(key,views.get(key).view);
    }
    entry.append(tabs);
    for (const [id,title,view] of items) {
      const button=actionButton(title);
      button.className='segment';
      button.addEventListener('click',()=>select(id));
      tabs.append(button);
      views.set(id,{view,button});
      entry.append(view);
    }
    select('overview');
    return select;
  }

  function workspaceHeader(entry, title, state, actions, feedback) {
    const header=document.createElement('header');
    header.className='zte-device-header';
    const mark=document.createElement('span');
    mark.className='zte-device-mark';
    mark.innerHTML=glyph('hardware');
    const identity=document.createElement('div');
    const identityRow=document.createElement('div');
    identityRow.className='zte-device-identity-row';
    state.className='zte-device-state';
    identityRow.append(title,state);
    identity.append(identityRow);
    header.append(mark,identity,actions);
    if (feedback) header.append(feedback);
    entry.append(header);
  }

  const simState = {'READY':'就绪', 'SIM PIN':'等待 PIN', 'SIM PUK':'等待 PUK'};
  const atState = {'candidate':'等待查询', 'in-use':'接口由系统占用', 'not-exposed':'当前未发现可用 AT 接口'};

  function updateReadings(container, values) {
    syncList(container, values, ([label]) => label, () => {
      const row = document.createElement('div');
      row.className = 'list-row';
      row.append(document.createElement('dt'), document.createElement('dd'));
      return row;
    }, (row, [label, value]) => {
      setText(row.firstElementChild, label);
      setText(row.lastElementChild, value);
    });
  }

  function modemCard() {
    const entry = document.createElement('section');
    entry.className = 'panel zte-external-device';
    const operation = document.createElement('output');
    operation.setAttribute('aria-live','polite');
    const name = document.createElement('h3');
    const state=document.createElement('span');
    const usb = document.createElement('dl');
    const details = document.createElement('dl');
    const radioDetails=document.createElement('dl');
    const controls = document.createElement('div');
    controls.className = 'advanced-actions';
    const read = actionButton('读取模块');
    const feedback = document.createElement('output');
    feedback.setAttribute('aria-live', 'polite');
    const readResult = document.createElement('span');
    readResult.className = 'zte-read-result';
    const readLabel = document.createElement('span');
    const readTime = document.createElement('time');
    readTime.title = '上次读取时间';
    readResult.append(readLabel, readTime);
    feedback.append(readResult);
    feedback.hidden = true;
    function showReadStatus(state, message, observedAt) {
      feedback.hidden = false;
      if (readResult.dataset.state !== state) readResult.dataset.state = state;
      setText(readLabel, message);
      readTime.hidden = !Number.isFinite(observedAt) || observedAt <= 0 || observedAt > 8.64e15;
      if (!readTime.hidden) {
        const observed = new Date(observedAt);
        const timestamp = observed.toISOString();
        if (readTime.dateTime !== timestamp) {
          readTime.dateTime = timestamp;
          setText(readTime, observed.toLocaleTimeString('zh-CN',{hour12:false}));
        }
      }
    }
    controls.append(read);
    const settings = document.createElement('div');
    settings.className = 'zte-external-policy';
    settings.hidden = true;
    const radioSettings = document.createElement('div');
    radioSettings.className = 'zte-external-policy-fields zte-external-radio-fields';
    const networkSettings = document.createElement('div');
    networkSettings.className = 'zte-external-policy-fields zte-external-policy-advanced';
    const linkSettings = document.createElement('div');
    linkSettings.className='form-grid zte-external-settings';
    linkSettings.hidden=true;
    const dataControls = document.createElement('div');
    dataControls.className = 'advanced-actions';
    dataControls.hidden = true;
    const links = document.createElement('div');
    links.className = 'advanced-actions';
    for (const [label, destination] of [['短信服务','sms'],['通话服务','calls']]) {
      const button = actionButton(label);
      button.addEventListener('click', () => {
        const id = device.deviceKey || device.id;
        if (destination === 'sms') {
          smsSourceView = 'external';
          smsDeviceView = id;
          nativePage('sms');
        } else {
          callSourceView = 'external';
          callDeviceView = id;
          openModule('calls');
        }
      });
      links.append(button);
    }
    controls.prepend(...links.children);
    feedback.className='zte-device-feedback';
    workspaceHeader(entry,name,state,controls,feedback);
    operation.className='zte-device-operation';
    details.hidden = true;
    let device, busy = false, readings, linked = false, shared = false, localShared = false;
    let readDevice, readProfile, completeRead = false, nextFullRead = 0;
    let liveReadings, radioReadPending = false, nextRadioRead = 0;
    const fieldSync = [];
    async function execute(label, action, values, receive, resultOutput=operation) {
      if (busy || device.offline) return;
      busy = true;
      entry.apply(device);
      showSaveResult(resultOutput, 'pending', '', label);
      try {
        const limit = action === 'scan-operators' ? 153000 : action === 'operator' ? 56000 :
          ['registration-diagnosis','data-allow'].includes(action) ? 37000 : 23000;
        const result = await (await post('external/usb', {action,device:device.id,...values},limit)).json();
        receive?.(result);
        if (result.saved && readings && values.value !== undefined) {
          readings.saved = {...readings.saved,[action]:values.value};
          if ((action==='auto-share' || action==='auto-local') && values.value==='1') readings.saved['auto-link']='1';
        }
        showSaveResult(resultOutput, 'success', action === 'registration-diagnosis' ? registrationDiagnosis(result) : result.message, label);
        if (action.startsWith('data-') || action === 'restart' || action==='rename') await refresh();
        if (!['restart', 'scan-operators', 'registration-diagnosis'].includes(action) && entry.isConnected && !device.offline) await readModule();
      } catch (error) {
        showSaveResult(resultOutput, 'error', error, label);
        if ((action === 'data-allow' || action.startsWith('apn')) && entry.isConnected && !device.offline) await readModule();
      } finally {
        busy = false;
        if (entry.isConnected) entry.apply(device);
      }
    }
    function command(label, action, values = () => ({}), confirmation, receive, resultOutput) {
      const button = actionButton(label);
      button.dataset.usbCommand = '';
      button.addEventListener('click', async () => {
        if (busy) return;
        const fields = values();
        if (confirmation && !await confirmAction(confirmation)) return;
        void execute(label, action, fields, receive, resultOutput);
      });
      return button;
    }

    function addSetting(title, control, actions, group=networkSettings) {
      const wrap = document.createElement('div');
      const row = document.createElement('div');
      row.className = 'advanced-actions';
      row.append(...actions);
      wrap.append(field(title,control),row);
      group.append(wrap);
      return wrap;
    }

    function selectSetting(label, action, options, selected, confirmation, group) {
      const select = document.createElement('select');
      for (const [value, title] of options) select.add(new Option(title, value));
      const picker = themedSelect(select, '当前未读取');
      const apply = command('应用' + label, action, () => ({value:select.value}), confirmation);
      let last;
      fieldSync.push(() => {
        const current = selected(readings || {});
        const supported = options.some(([value]) => value === current);
        const available = current !== undefined;
        const enabled = Boolean(device?.at === 'candidate' && !device.offline && !busy && available);
        select.disabled = !enabled;
        if (last !== current) {
          select.value = supported ? current : '';
          last = current;
        }
        syncPickers.get(select)?.();
        apply.disabled = !enabled || !select.value;
      });
      select.addEventListener('change', () => apply.disabled = busy || !select.value);
      addSetting(label, picker, [apply],group);
    }

    function toggleSetting(label, action) {
      const input = document.createElement('input');
      input.type = 'checkbox';
      input.setAttribute('role','switch');
      linkSettings.append(switchRow(label,input));
      fieldSync.push(() => {
        input.checked = readings?.saved?.[action] === '1';
        input.disabled = busy || device.offline || device.at !== 'candidate' || !readings?.iccid;
      });
      input.addEventListener('change', () => void execute(label,action,{value:input.checked?'1':'0'}));
    }
    const mobileData = document.createElement('input');
    mobileData.type = 'checkbox';
    mobileData.setAttribute('role', 'switch');
    const mobileDataRow = switchRow('移动数据', mobileData);
    const mobileDataFeedback = document.createElement('output');
    mobileDataFeedback.hidden = true;
    const mobileDataControls = document.createElement('div');
    mobileDataControls.className = 'zte-external-mobile-data';
    mobileDataControls.append(mobileDataRow, mobileDataFeedback);
    settings.append(mobileDataControls, radioSettings, networkSettings);
    fieldSync.push(() => {
      mobileData.checked = readings?.saved?.['data-allow'] === '1' && readings?.pdpActive === true;
      mobileData.disabled = busy || device.offline || device.at !== 'candidate' || !readings?.iccid ||
        typeof readings.pdpActive !== 'boolean';
    });
    mobileData.addEventListener('change', () => {
      mobileDataFeedback.hidden = false;
      const enabled = mobileData.checked;
      void execute(enabled ? '开启移动数据' : '关闭移动数据', 'data-allow', {value:enabled?'1':'0',iccid:readings?.iccid}, result => {
        if (readings) readings.pdpActive = result.pdpActive;
      }, mobileDataFeedback);
    });
    toggleSetting('自动恢复网卡', 'auto-link');
    toggleSetting('自动恢复共享', 'auto-share');
    toggleSetting('自动恢复本机出口', 'auto-local');
    selectSetting('射频', 'radio', [['1','开启'],['4','飞行模式'],['0','最低功能']], info => info.radio, '更改扩展设备射频会中断该模块的网络。继续？',radioSettings);
    selectSetting('制式', 'network', [['0','自动选网'],['3','仅 LTE']], info => info.scanMode,undefined,radioSettings);
    selectSetting('漫游', 'roaming', [['1','禁止漫游'],['2','允许漫游'],['255','SIM 默认']], info => info.roaming,undefined,radioSettings);
    selectSetting('网卡', 'usb-mode', [['0','QMI'],['1','ECM']],
      info => ({QMI:'0', ECM:'1'})[info.networkMode], '保存 USB 网卡模式后，需重启扩展设备生效。继续？',linkSettings);
    const apnCard = block('APN 配置', 'external-apn');
    const apnContent = apnCard.querySelector('.advanced-content');
    const apnOverview = document.createElement('dl');
    const apnList = document.createElement('div');
    apnList.className = 'zte-apn-list';
    const apnStatus = document.createElement('p');
    apnStatus.className = 'field-note';
    const apnForm = document.createElement('form');
    const apnEditor = document.createElement('div');
    apnEditor.className = 'advanced-fields zte-apn-fields';
    const configName = document.createElement('input');
    configName.maxLength = 64;
    configName.placeholder = '留空使用接入点名称';
    const customAPN = document.createElement('input');
    customAPN.type = 'text';
    customAPN.placeholder = '例如 internet';
    customAPN.maxLength = 100;
    customAPN.required = true;
    customAPN.spellcheck = false;
    customAPN.autocapitalize = 'none';
    const auth = document.createElement('select');
    auth.name = 'apn_authentication';
    auth.append(new Option('沿用当前',''), new Option('无','0'), new Option('PAP','1'), new Option('CHAP','2'));
    const protocol = document.createElement('select');
    protocol.name = 'apn_protocol';
    const protocols = {IP:'IPv4', IPV6:'IPv6', IPV4V6:'IPv4 / IPv6'};
    protocol.append(new Option('沿用当前',''), ...Object.entries(protocols).map(([value,label]) => new Option(label,value)));
    configName.name = 'apnname';
    apnEditor.append(field('配置名称', configName), field('APN 接入点', customAPN));
    const extraFields = [
      ['用户名','apn_user','text',95],
      ['密码','apn_pw','password',95],
      ['代理服务器','apn_agent','text',253],
      ['代理端口','apn_port','number',5],
      ['MNC','apn_mnc','text',3],
      ['认证方式',auth],
      ['协议',protocol],
      ['APN 类型','apn_type','text',64],
      ['承载系统','apn_loadbearingos','text',16],
    ].map(([label,name,type,maxLength]) => {
      if (name instanceof HTMLSelectElement) {
        apnEditor.append(field(label,themedSelect(name,'沿用当前')));
        return name;
      }
      const input = document.createElement('input');
      input.name = name;
      input.type = type;
      input.maxLength = maxLength;
      input.autocomplete = 'off';
      if (name === 'apn_port') {
        input.min = '1';
        input.max = '65535';
      }
      apnEditor.append(field(label,input));
      return input;
    });
    const apnInputs = [configName, customAPN, ...extraFields];
    const apnActions = document.createElement('div');
    apnActions.className = 'advanced-actions';
    const addAPN = actionButton('添加配置');
    addAPN.type = 'submit';
    apnActions.append(addAPN);
    apnForm.append(apnEditor, apnActions);
    const apnFeedback = document.createElement('output');
    apnFeedback.setAttribute('aria-live', 'polite');
    const apnContexts = document.createElement('dl');
    apnContent.append(apnOverview, apnStatus, apnList, apnForm, apnFeedback, apnContexts);
    tip(apnContent, '协议和认证在启用配置时写入模组。代理服务器、端口、MNC、APN 类型和承载系统随配置保存，供查询。');
    const apnAvailable = () => !busy && !device.offline && !!readings?.iccid && !readings.stale && device.at === 'candidate';
    const apnFields = value => ({value,iccid:readings?.iccid});
    const receiveAPNs = result => {
      if (readings && Array.isArray(result.savedAPNs)) readings.savedAPNs = result.savedAPNs;
      if (readings && result.apnProfiles) readings.apnProfiles = result.apnProfiles;
    };
    const resetAPNForm = () => {
      for (const input of apnInputs) input.value = '';
    };
    let lastAPNSIM;
    function syncAPNControls() {
      if (readings?.iccid !== lastAPNSIM) {
        lastAPNSIM = readings?.iccid;
        resetAPNForm();
        setText(apnFeedback, '');
      }
      const active = readings?.saved?.apn || '';
      const modemAPN = readings?.primaryAPN;
      const profiles = readings?.apnProfiles || {};
      const choices = ['', ...new Set([...(readings?.savedAPNs || []),active].filter(Boolean))];
      const available = apnAvailable();
      updateReadings(apnOverview, [['当前配置', profiles[active]?.name || active || '自动'], ['当前接入点', modemAPN ?? '读取中']]);
      syncList(apnList, choices, value => value, value => {
        const row = document.createElement('div');
        row.className = 'config-row';
        const identity = document.createElement('div');
        identity.append(document.createElement('strong'), document.createElement('small'));
        const actions = document.createElement('div');
        actions.className = 'advanced-actions';
        const apply = actionButton('启用配置');
        apply.addEventListener('click', async () => {
          const fields = apnFields(value);
          if (!apnAvailable() || !await confirmAction('切换 APN 时扩展设备可能短暂断开网络。继续？')) return;
          void execute('启用配置', 'apn', fields, undefined, apnFeedback);
        });
        const remove = actionButton('删除配置');
        remove.hidden = !value;
        remove.addEventListener('click', async () => {
          const fields = apnFields(value);
          if (!apnAvailable() || !await confirmAction('删除所选 APN 配置？', [['APN 接入点',value]])) return;
          void execute('删除配置', 'apn-remove', fields, receiveAPNs, apnFeedback);
        });
        actions.append(apply, remove);
        row.append(identity, actions);
        return row;
      }, (row,value) => {
        const [identity,actions] = row.children;
        const profile = profiles[value] || {};
        setText(identity.firstChild, profile.name || value || '自动');
        setText(identity.lastChild, [
          profile.name && value, protocols[profile.protocol], ({'0':'无认证','1':'PAP','2':'CHAP'})[profile.auth],
          profile.user, profile.server && [profile.server,profile.port].filter(Boolean).join(' / '),
          profile.mnc && 'MNC ' + profile.mnc, profile.type, profile.bearer && '承载 ' + profile.bearer,
          value === active && '当前配置',
        ].filter(Boolean).join(' · '));
        actions.firstChild.disabled = !available || !readings?.apnType ||
          (value === active && value === modemAPN && !profile.auth && (!profile.protocol || profile.protocol === readings.apnType));
        actions.lastChild.disabled = !available || value === active;
      });
      const draft = customAPN.value.trim();
      const currentProtocol = protocols[readings?.apnType];
      setText(protocol.options[0], currentProtocol ? '沿用当前 · ' + currentProtocol : '沿用当前');
      for (const input of apnInputs) {
        input.disabled = !available;
        syncPickers.get(input)?.();
      }
      addAPN.disabled = !available || !/^[a-z0-9][a-z0-9.-]{0,99}$/i.test(draft) || choices.includes(draft);
      setText(apnStatus, readings?.stale ? '模组配置为上次读数，刷新后可修改。' :
        modemAPN !== undefined && modemAPN !== active ? (active ? '模组配置与当前卡策略不同，可重新应用当前配置。' :
          '当前卡策略为自动，模组仍设有 APN。启用「自动」可清除主数据 APN 的手动配置。') : '');
      apnStatus.hidden = !apnStatus.textContent;
      updateReadings(apnContexts, (readings?.apnContexts || []).map(({cid,protocol,apn}) => [
        'CID ' + cid,[apn || '自动',protocol,cid === 1 ? '模组主数据配置' : ''].filter(Boolean).join(' · '),
      ]));
      apnContexts.hidden = !apnContexts.childElementCount;
    }
    fieldSync.push(syncAPNControls);
    customAPN.addEventListener('input', syncAPNControls);
    apnForm.addEventListener('submit', event => {
      event.preventDefault();
      if (addAPN.disabled) return;
      const fields = Object.fromEntries(new FormData(apnForm));
      void execute('添加配置', 'apn-add', {...apnFields(customAPN.value.trim()), ...fields}, result => {
        receiveAPNs(result);
        resetAPNForm();
      }, apnFeedback);
    });
    const mask = document.createElement('input');
    mask.maxLength=34;
    mask.placeholder = '例如 0x5';
    mask.spellcheck = false;
    const saveBands = command('保存频段','bands',()=>({value:mask.value.trim()}),'限制扩展设备 LTE 频段？');
    const bandList = document.createElement('div');
    bandList.className = 'zte-band-choices';
    const setBandMask = selected => {
      let value=0n;
      for (const band of selected) value |= 1n << BigInt(band-1);
      mask.value = '0x' + value.toString(16);
    };
    function maskBands(value) {
      if (!/^0x[0-9a-f]{1,32}$/i.test(value || '')) return [];
      const bits = BigInt(value);
      return Array.from({length:128}, (_,i) => i+1).filter(i => (bits & (1n << BigInt(i-1))) !== 0n);
    }
    const redrawBands = () => {
      const selected = new Set(maskBands(mask.value.trim()));
      const offered=[...new Set([...maskBands(readings?.saved?.['band-baseline'] || ''),...maskBands(readings?.lteMask)])].sort((a,b)=>a-b);
      syncList(bandList,offered,band=>band,()=>{
        const button=actionButton('');
        button.addEventListener('click',()=>{
          const choice = new Set(maskBands(mask.value.trim()));
          if (choice.has(button.band)) choice.delete(button.band);
          else choice.add(button.band);
          setBandMask(choice);
          redrawBands();
        });
        return button;
      },(button,band)=>{
        button.band=band;
        button.disabled=mask.disabled;
        button.setAttribute('aria-pressed',String(selected.has(band)));
        button.classList.toggle('primary',selected.has(band));
        button.classList.toggle('quiet',!selected.has(band));
        setText(button,'B'+band);
      });
      saveBands.disabled = mask.disabled || !selected.size;
    };
    mask.addEventListener('input',redrawBands);
    let lastMask;
    fieldSync.push(() => {
      if (readings?.lteMask !== lastMask) {
        lastMask=readings?.lteMask;
        mask.value=lastMask || '';
      }
      mask.disabled=busy || device.offline || device.at!=='candidate' || !lastMask;
      redrawBands();
    });
    const bandSection=addSetting('十六进制掩码',mask,[saveBands]);
    const bandDetails=document.createElement('details');
    bandDetails.className='zte-external-bands';
    const bandTitle=document.createElement('summary');
    bandTitle.textContent='LTE 频段';
    const bandNote=document.createElement('p');
    bandNote.className='hint';
    bandNote.textContent='选中项是允许模组搜索的频段。掩码由选中的 B 编号自动生成。';
    const bandBody=document.createElement('div');
    bandBody.className='zte-external-band-fields';
    bandSection.replaceWith(bandDetails);
    bandDetails.append(bandTitle,bandBody);
    bandBody.append(bandList,bandNote,bandSection);
    const cellCard = block('小区锁定', 'external-cell-lock');
    const externalCellState = () => {
      const [arfcn, cellid] = (readings?.cellLock || '').split(':');
      return {lock:cellid === undefined ? '0' : '1', rat:'7', arfcn, cellid,
        neighbors:(readings?.neighbors || []).map(item => ({...item, rat:'7'}))};
    };
    const cellControls = cellLockControls(cellCard.querySelector('.advanced-content'), async values => {
      if (busy || device.offline) throw new Error('扩展设备暂时不可用');
      const value = values.lock ? values.arfcn + ':' + values.cellid : '0';
      busy = true;
      entry.apply(device);
      try {
        const result = await (await post('external/usb', {action:'cell-lock', device:device.id, value})).json();
        if (readings) readings.cellLock = result.cellLock ?? value;
        return externalCellState();
      } finally {
        busy = false;
        entry.apply(device);
      }
    }, true);
    fieldSync.push(() => cellControls.render(externalCellState(),
      !busy && !device.offline && device.at === 'candidate' && !readings?.stale && readings?.cellLock !== undefined));
    const carrier=document.createElement('select');
    const operatorCard = block('运营商选择', 'external-operator', true);
    const {current: carrierStatus, actions: operatorActions, status: operatorResult} =
      operatorControls(operatorCard.querySelector('.advanced-content'), carrier);
    const applyCarrier=command('选择网络','operator',()=>({value:carrier.value}),'切换扩展设备的运营商？',undefined,operatorResult);
    const autoCarrier=command('自动选网','operator',()=>({value:'auto'}),'切换扩展设备为自动选网？',undefined,operatorResult);
    const scanCarriers=command('扫描网络','scan-operators',undefined,'扫描运营商会暂时占用扩展设备。继续？',data=>{
      const previous=carrier.value;
      syncOptions(carrier, (data.operators || []).map(item=>new Option([item.name,item.plmn].filter(Boolean).join(' · '),item.plmn)));
      if ([...carrier.options].some(option=>option.value===previous)) carrier.value=previous;
      syncPickers.get(carrier)?.();
    },operatorResult);
    const diagnose = command('驻网诊断', 'registration-diagnosis', undefined, undefined, undefined, operatorResult);
    operatorActions.append(scanCarriers,applyCarrier,autoCarrier,diagnose);
    let lastOperator;
    fieldSync.push(()=>{
      const current = readings?.operatorMode === '0' ? '' : readings?.manualPLMN;
      const name = readings?.operatorName || '';
      carrierStatus.hidden = !name;
      setText(carrierStatus, name);
      if (current && current!==lastOperator) {
        lastOperator=current;
        if (![...carrier.options].some(option=>option.value===current)) carrier.add(new Option(current,current));
        carrier.value=current;
      }
      carrier.disabled=busy || device.offline || !readings?.operatorMode;
      scanCarriers.disabled=autoCarrier.disabled=carrier.disabled || linked;
      applyCarrier.disabled=scanCarriers.disabled || !carrier.value;
      diagnose.disabled=busy || device.offline || device.at !== 'candidate';
      syncPickers.get(carrier)?.();
    });
    carrier.addEventListener('change', () => {applyCarrier.disabled = scanCarriers.disabled || !carrier.value;});
    const restart = command('重启模块', 'restart', undefined, '确认只重启扩展设备？');
    controls.append(restart);
    const connect = command('连接网卡', 'data-connect', undefined, '为扩展设备申请 IPv4 地址？此操作会使用模块的移动流量。');
    const disconnect = command('断开网卡', 'data-disconnect');
    const test = command('检测公网', 'data-test');
    const share = command('热点共享', 'data-share', undefined, '让热点客户端使用扩展设备的 IPv4 流量？');
    const unshare = command('停止共享', 'data-unshare');
    const useLocal = command('本机出口', 'data-local', undefined, '让 U30 Air 使用扩展设备的 IPv4 流量？');
    const stopLocal = command('恢复出口', 'data-unlocal');
    dataControls.append(connect, disconnect, test, share, unshare, useLocal, stopLocal);
    const shareNote=document.createElement('p');
    shareNote.className='hint zte-external-share-note';
    shareNote.textContent='本机出口供 U30 Air 使用扩展 IPv4 网络。热点共享供接入热点的设备使用。';
    const diagnostics = [
      ['设备信息','ATI'], ['IMEI','AT+CGSN'], ['ICCID','AT+QCCID'],
      ['SIM 状态','AT+CPIN?'], ['网络制式','AT+QNWINFO'], ['信号','AT+CSQ'], ['驻网状态','AT+CEREG?'], ['最近错误','AT+CEER'],
      ['服务小区','AT+QENG="servingcell"'], ['邻区','AT+QENG="neighbourcell"'], ['数据承载','AT+CGACT?'],
    ];
    const atInput=document.createElement('input');
    atInput.spellcheck=false;
    atInput.autocomplete='off';
    atInput.placeholder='例如 AT+CSQ';
    const presets=document.createElement('select');
    presets.add(new Option('诊断快捷指令',''));
    for (const [label,query] of diagnostics) presets.add(new Option(label+' · '+query,query));
    const atPicker=themedSelect(presets,'诊断快捷指令');
    presets.addEventListener('change',()=>{atInput.value=presets.value;atInput.focus();});
    const atSend=actionButton('发送');
    const atResult=document.createElement('pre');
    atResult.hidden=true;
    const ussdResult=document.createElement('pre');
    ussdResult.hidden=true;
    const atActions=document.createElement('form');
    atActions.className='zte-external-command-form';
    atActions.append(field('快捷指令',atPicker),field('AT 命令',atInput),atSend);
    atSend.type='submit';
    const ussd=document.createElement('input');
    ussd.placeholder='例如 *#100#';
    ussd.autocomplete='off';
    const sendUSSD=actionButton('发送');
    const ussdActions=document.createElement('form');
    ussdActions.className='zte-external-command-form';
    ussdActions.append(field('USSD 指令',ussd),sendUSSD);
    sendUSSD.type='submit';
    const simView=workspaceSection('');
    let mountedSIM, simProfile;
    function showSIM() {
      if (!device || device.offline) {
        if (mountedSIM || !simView.firstElementChild) {
          simView.replaceChildren();
          tip(simView,'扩展设备离线');
        }
        mountedSIM = simProfile = undefined;
        return;
      }
      if (mountedSIM === device.id) {
        if (device.profileKey && simProfile !== device.profileKey) {
          simProfile = device.profileKey;
          const card = simView.firstElementChild;
          if (card && refreshBlocked(card)) deferRefresh(card);
          else void card?.refreshSIM?.();
        }
        return;
      }
      mountedSIM = device.id;
      simProfile = device.profileKey;
      simView.replaceChildren(...externalSIMPanel(device));
    }
    const renameInput=document.createElement('input');
    renameInput.type='text';
    renameInput.placeholder='留空恢复原名';
    renameInput.maxLength=64;
    const saveName=actionButton('保存名称');
    const renameForm=document.createElement('form');
    renameForm.className='zte-device-rename';
    addSetting('自定义名称',renameInput,[saveName],renameForm);
    const renameResult=document.createElement('output');
    renameForm.append(renameResult);
    renameForm.addEventListener('submit',event=>{
      event.preventDefault();
      if (!saveName.disabled) void execute('保存名称','rename',{value:renameInput.value},undefined,renameResult);
    });
    saveName.type='submit';
    let previousName;
    const overview=workspaceSection('');
    overview.classList.add('zte-device-facts');
    const stage=workspaceSection('连接状态');
    stage.classList.add('zte-device-connection');
    const connection=document.createElement('p');
    const signal=document.createElement('strong');
    connection.className='zte-device-connection-text';
    stage.append(connection,signal);
    overview.append(stage,workspaceSection('蜂窝运行状态',radioDetails),workspaceSection('设备及 SIM',details),
      workspaceSection('地址及网络',usb,dataControls,shareNote));
    const selectView=workspaceViews(entry,[
      ['overview','设备总览',overview],
      ['sim','SIM 管理',simView],
      ['at','AT 指令',workspaceSection('AT 命令',atActions,atResult)],
      ['ussd','USSD',workspaceSection('运营商 USSD',ussdActions,ussdResult)],
      ['policy','卡策略',workspaceSection('蜂窝网络策略',settings,cellCard,operatorCard)],
      ['config','设备配置',Object.assign(workspaceSection('',workspaceSection('设备名称',renameForm),workspaceSection('网卡',linkSettings),apnCard),{className:'zte-device-workspace-section zte-device-facts zte-settings-facts'})],
    ],key=>{
      entry.activeView=key;
      if (key==='sim') showSIM();
      else if (device && ['overview','policy','config'].includes(key)) void readClick();
    });
    const rename=actionButton('重命名');
    rename.addEventListener('click',()=>{
      selectView('config');
      renameInput.focus();
    });
    controls.append(rename);
    entry.append(operation);
    const sendDiagnostic=async (path, value, key, timeout, output) => {
      if (busy || device.offline) return;
      busy=true;
      entry.apply(device);
      output.hidden=false;
      setText(output,'正在等待扩展设备响应');
      try {
        const data=await (await post(path,{source:'external',device:device.id,command:value},timeout)).json();
        setText(output,data[key]);
      } catch (error) { setText(output,error.message); }
      finally {busy=false;if (entry.isConnected) entry.apply(device);}
    };
    atActions.addEventListener('submit',event=>{
      event.preventDefault();
      if (!atSend.disabled && atInput.value.trim()) void sendDiagnostic('at',atInput.value.trim(),'result',9000,atResult);
    });
    ussdActions.addEventListener('submit',async event=>{
      event.preventDefault();
      if (!sendUSSD.disabled && ussd.value.trim() && await confirmAction('通过外接线路发送 USSD？')) {
        void sendDiagnostic('sms/ussd',ussd.value.trim(),'text',34000,ussdResult);
      }
    });

    entry.apply = (next, refreshControls = true) => {
      const deviceChanged = device?.id !== next.id || device?.offline && !next.offline;
      const profileChanged = Boolean(next.profileKey && readProfile && next.profileKey !== readProfile);
      const availabilityChanged = next.offline !== device?.offline || next.at !== device?.at;
      const routeChanged = (next.dataConnected ?? linked) !== linked ||
        (next.hotspotShared ?? shared) !== shared || (next.localShared ?? localShared) !== localShared;
      const networkModeChanged = (next.networks || []).some(n => n.driver === 'cdc_ether') !==
        (device?.networks || []).some(n => n.driver === 'cdc_ether');
      device = next;
      if (deviceChanged || profileChanged) {
        completeRead = false;
        nextFullRead = 0;
        nextRadioRead = 0;
        if (profileChanged || readDevice !== next.id) {
          readDevice = undefined;
          readings = liveReadings = undefined;
        }
      }
      if (next.profileKey) readProfile = next.profileKey;
      linked = next.dataConnected ?? linked;
      shared = next.hotspotShared ?? shared;
      localShared = next.localShared ?? localShared;
      const available = !next.offline && next.at === 'candidate';
      const verified = available && readings?.device===next.id;
      setText(name,next.name || next.product);
      setText(state,next.offline?'离线':verified?'可管理':'已接入');
      state.dataset.tone=verified?'online':next.offline?'offline':'pending';
      setText(connection,next.offline?'模块暂未连接':
        [(liveReadings || readings)?.operatorName, (liveReadings || readings)?.access, linked?'网卡已连接':'网卡未连接',
          shared&&'热点出口',localShared&&'本机出口'].filter(Boolean).join(' · '));
      setText(signal,next.offline?'':number((liveReadings || readings)?.signalDbm,' dBm'));
      if (refreshControls || deviceChanged || profileChanged || availabilityChanged || routeChanged || networkModeChanged) {
        const ecm = (next.networks || []).some(n => n.driver === 'cdc_ether');
        read.disabled = busy || !available;
        rename.disabled=renameInput.disabled=saveName.disabled=busy || !verified;
        const savedName=next.name || '';
        if (previousName!==savedName) {
          previousName=savedName;
          syncValue(renameInput, savedName);
        }
        for (const button of entry.querySelectorAll('[data-usb-command]')) button.disabled = busy || !available || !readings;
        for (const sync of fieldSync) sync();
        const allowed = readings?.saved?.['data-allow'] === '1';
        shareNote.hidden=dataControls.hidden = !ecm && !linked && !readings;
        connect.disabled = busy || !verified || !allowed || !ecm || linked;
        disconnect.disabled = test.disabled = busy || !available || !linked;
        share.disabled = busy || !verified || !allowed || !linked || shared;
        unshare.disabled = busy || !available || !shared;
        useLocal.disabled = busy || !verified || !allowed || !linked || localShared;
        stopLocal.disabled = busy || !available || !localShared;
        settings.hidden = !readings;
        linkSettings.hidden = !readings;
        if (!verified) {
          for (const group of [settings,linkSettings]) for (const control of group.querySelectorAll('button,input,select')) control.disabled=true;
          mobileData.disabled=true;
          restart.disabled=true;
        }
        atSend.disabled=atInput.disabled=sendUSSD.disabled=ussd.disabled=busy || !available;
      }
      if (next.offline) {
        if (readings) showReadStatus('warning','设备离线 · 显示上次结果',readings.observedAt);
      }
      if (entry.activeView==='sim') showSIM();
      if (available && !entry.hidden && !completeRead && Date.now() >= nextFullRead) {
        queueMicrotask(() => void readClick(false, true));
      }
      const networks = next.networks || [];
      updateReadings(usb, [
        ['AT 通道', next.offline ? '离线' : available && readings ? '已响应' : atState[next.at] || '读取中'],
        ...networks.map(({name, driver, carrier, addresses}) => [
          name, [driver, carrier === '1' ? '链路已连接' : carrier === '0' ? '链路未连接' : '链路状态未知',
            addresses?.length ? addresses.join('、') : '尚无地址'].filter(Boolean).join(' · '),
        ]),
        ...(networks.length ? [] : [['数据网卡', readings?.networkMode ? readings.networkMode + ' · 系统未枚举网卡' : '尚未枚举']]),
      ]);
    };
    function renderRadio(info) {
      const radioValues=[
        ['SIM 状态', simState[info.sim] || info.sim],
        ['LTE 注册', simRegistration(info)],
        ['运营商', info.operatorName || '读取中'],
        ['频段 / 信道', [info.access, info.band, info.channel].filter(Boolean).join(' · ')],
        ['信号', number(info.signalDbm, ' dBm')],
        ['USB 网卡模式', info.networkMode],
        ['服务小区',info.cell && [info.cell.cellID,'PCI '+info.cell.pci,'EARFCN '+info.cell.earfcn,'TAC '+info.cell.tac].join(' · ')],
        ['LTE 信号',info.cell && ['RSRP '+info.cell.rsrp+' dBm','RSRQ '+info.cell.rsrq+' dB','SINR '+info.cell.sinr+' dB'].join(' · ')],
        ['检测到的邻区',info.neighbors?.length ? info.neighbors.map(n=>n.earfcn+':'+n.pci).join('、') : ''],
        ['短信缓冲', info.smsStorage === 'ME' ? '模块内存' : info.smsStorage === 'SM' ? '当前仍是 SIM，等待切换' : info.smsStorage],
      ].filter(([,value]) => value);
      updateReadings(radioDetails, radioValues);
      setText(signal, device.offline ? '' : number(info.signalDbm, ' dBm'));
      if (!device.offline) setText(connection, [info.operatorName, info.access, linked ? '网卡已连接' : '网卡未连接',
        shared && '热点出口', localShared && '本机出口'].filter(Boolean).join(' · '));
    }

    entry.refreshRadio = async () => {
      if (!entry.isConnected || entry.hidden || entry.activeView !== 'overview' || !completeRead ||
          busy || readingModule || radioReadPending || device.offline || Date.now() < nextRadioRead) return;
      const {id,profileKey} = device;
      radioReadPending = true;
      nextRadioRead = Date.now() + 15000;
      try {
        const latest = await (await post('external/usb', {action:'radio-sample', device:id}, 6500)).json();
        if (!pollVisible(entry) || device.id !== id || device.profileKey !== profileKey || device.offline || busy || !completeRead) return;
        liveReadings = {...liveReadings, ...latest};
        renderRadio(liveReadings);
      } catch {
        // Keep the last confirmed radio readings while the modem is busy.
      } finally {
        radioReadPending = false;
      }
    };

    async function readModule(fresh, background) {
      const {id, profileKey} = device;
      if (fresh || !readings) showReadStatus('pending','正在读取');
      try {
        const info = await (await post('external/usb', {action:'query', device:id,fresh})).json();
        if (!entry.isConnected || device.id !== id || device.offline || profileKey && device.profileKey !== profileKey ||
            background && (busy || refreshBlocked(entry))) return;
        if (info.device !== id) throw new Error('模块已变更，请重新扫描');
        if (!readings || info.iccid && info.iccid !== readings.iccid || !info.partial && !info.stale) readings = info;
        else readings = {...readings, ...Object.fromEntries(Object.entries(info).filter(([,value])=>value != null))};
        const snapshot = readings;
        const values = [
          ['模块信息', snapshot.identity],
          ['固件版本', snapshot.firmware || '读取中'],
          ['主机网络接口', (device.networks || []).map(n=>n.name).filter(Boolean).join('、') || '尚未枚举网卡'],
          ['USB 接口', device.port || device.id.split('/')[0]],
          ['USB 标识', device.usbID],
          ['IMEI',snapshot.imei || '读取中'], ['IMSI',snapshot.imsi || '读取中'],
          ['ICCID', snapshot.iccid],
          ['EID', Array.isArray(snapshot.eids) ? snapshot.eids.join('、') || '读取中' : '读取中'],
          ['手机号码',snapshot.phone],
          ['短信归档','U30 Air 本机'],
        ].filter(([,value]) => value);
        updateReadings(details, values);
        liveReadings = snapshot;
        renderRadio(snapshot);
        readDevice = id;
        completeRead = info.partial !== true && info.stale !== true;
        details.hidden = !values.length;
        const message = info.stale ? '显示上次结果' : info.partial ? '已更新部分数据' : '读取成功';
        showReadStatus(info.stale || info.partial ? 'warning' : 'success',message,info.observedAt);
      } catch (error) {
        if (entry.isConnected && !device.offline) {
          showReadStatus(readings ? 'warning' : 'error',readings ? '读取暂缓 · 显示上次结果' : error.message,readings?.observedAt);
        }
      }
    }
    let readingModule = false;
    let retryDelay = 15000;
    async function readClick(fresh = false, background = false) {
      if (!entry.isConnected || readingModule || busy || device.offline || device.at !== 'candidate' ||
          !fresh && completeRead || background && (refreshBlocked(entry) || Date.now() < nextFullRead)) return;
      readingModule = true;
      nextFullRead = Date.now() + 15000;
      nextRadioRead = Date.now() + 15000;
      if (!background) {
        busy = true;
        entry.apply(device);
      }
      try {
        await readModule(fresh, background);
      } finally {
        retryDelay = completeRead || fresh ? 15000 : Math.min(retryDelay * 2, 120000);
        nextFullRead = Date.now() + retryDelay;
        readingModule = false;
        if (!background) busy = false;
        if (entry.isConnected && (!background || !busy && !refreshBlocked(entry))) entry.apply(device);
      }
    }
    entry.refreshAT = readClick;
    read.addEventListener('click', () => void readClick(true));
    return entry;
  }

  let timer;
  const known=new Map();
  const portOf=device=>device.port || device.id.split('/')[0];
  function selectPort(port) {
    selectedPort=port;
    try {sessionStorage.setItem('zte-device-workspace',port);} catch {}
    for (const button of chooser.querySelectorAll('button')) button.setAttribute('aria-pressed',String(button.devicePort===port));
    for (const entry of list.children) {
      entry.hidden=entry.devicePort!==port;
      if (!entry.hidden) void entry.refreshAT?.();
    }
  }
  const refresh = registerRefresh(card, () => refreshDevices(true), () => refreshDevices(false));
  async function refreshDevices(full) {
    clearTimeout(timer);
    try {
      const data = await (await post('external/usb')).json();
      const role = {host:'USB 主机', device:'USB 设备端'}[data.usbRole] || 'USB 角色未知';
      const devices = data.devices || [];
      if (card.isConnected && !refreshBlocked(card)) {
        const online=new Set(devices.map(portOf));
        for (const device of devices) {
          const port=portOf(device);
          if (device.deviceKey) {
            for (const [priorPort, prior] of known) {
              if (!online.has(priorPort) && prior.deviceKey===device.deviceKey) {
                known.delete(priorPort);
                if (selectedPort===priorPort) selectedPort=port;
              }
            }
          }
          known.set(port,device);
        }
        const visible=[...known.values()].map(device=>online.has(portOf(device))?device:
          {...device,offline:true,dataConnected:false,hotspotShared:false,networks:[]});
        if (!visible.some(device=>portOf(device)===selectedPort)) {
          const first=devices[0] || visible[0];
          selectedPort=first ? portOf(first) : '';
        }
        setText(status, role+' · '+devices.length+' / '+visible.length+' 台在线');
        syncList(chooser,visible,portOf,()=>{
          const button=actionButton('');
          button.className='zte-extension-device-choice';
          const mark=document.createElement('span');
          mark.className='zte-device-dot';
          mark.setAttribute('aria-hidden','true');
          const label=document.createElement('span');
          label.append(document.createElement('strong'),document.createElement('small'));
          button.append(mark,label);
          button.addEventListener('click',()=>selectPort(button.devicePort));
          return button;
        },(button,device)=>{
          const port=button.devicePort=portOf(device);
          button.deviceOffline=Boolean(device.offline);
          button.deviceSearch=[device.name,device.product,port,device.usbID,...(device.networks || []).map(item=>item.name)].filter(Boolean).join(' ').toLowerCase();
          button.setAttribute('aria-pressed',String(port===selectedPort));
          button.firstElementChild.dataset.tone=device.offline?'offline':'online';
          const label=button.lastElementChild;
          setText(label.firstElementChild,device.name || device.product);
          setText(label.lastElementChild,'USB '+port+' · '+
            (device.offline?'离线':device.hotspotShared?'热点出口':device.dataConnected?'网卡已连接':'在线'));
        });
        filterDevices();
        syncList(list,visible,portOf,modemCard,(entry,device)=>{
          entry.devicePort=portOf(device);
          entry.hidden=entry.devicePort!==selectedPort;
          entry.apply?.(device, full);
          if (!entry.hidden && !device.offline) {
            if (full) void entry.refreshAT?.(true);
            else void entry.refreshRadio?.();
          }
        });
      }
      return true;
    } catch (error) {
      if (card.isConnected && (full || !known.size)) setText(status, error.message);
      return false;
    } finally {
      if (canPoll(card, poll)) timer = setTimeout(poll, 5000);
    }
  }
  const poll = () => {
    if (!canPoll(card, poll)) return;
    if (refreshBlocked(card)) {
      timer = setTimeout(poll, 5000);
      return;
    }
    void refresh(true);
  };
  scan.addEventListener('click', async () => {
    scan.disabled = true;
    setText(scan, '扫描中');
    setText(scanResult, '正在扫描 USB');
    const done = await refresh();
    if (card.isConnected) {
      setText(scanResult, (done ? '扫描完成' : '扫描失败') + ' · ' + new Date().toLocaleTimeString('zh-CN', {hour12:false}));
      setText(scan, '重新扫描');
      scan.disabled = false;
    }
  });
  void refresh();
  return card;
}

function hostMappingsPanel() {
  const card = block('热点域名映射', 'host-mappings');
  const content = card.querySelector('.advanced-content');
  const form = document.createElement('form');
  const fields = document.createElement('fieldset');
  fields.disabled = true;
  const rules = document.createElement('div');
  rules.className = 'zte-host-rules';
  const empty = document.createElement('p');
  empty.className = 'field-note';
  empty.textContent = '暂无映射';
  const add = actionButton('添加映射');
  const save = actionButton('保存映射');
  save.type = 'submit';
  const actions = document.createElement('div');
  actions.className = 'advanced-actions';
  actions.append(add, save);
  const status = document.createElement('p');
  status.className = 'field-note';
  status.textContent = '正在检查热点 DNS';
  status.setAttribute('aria-live', 'polite');
  const result = document.createElement('output');
  result.setAttribute('aria-live', 'polite');
  const entries = new Map();
  let revision, baseline, saving = false;
  const values = () => Array.from(rules.children, row => ({domain:entries.get(row).domain.value, ip:entries.get(row).ip.value}));

  function createRule(record = {}) {
    const row = document.createElement('div');
    row.className = 'zte-host-row';
    const domain = document.createElement('input');
    domain.value = record.domain ?? '';
    domain.placeholder = 'nas.home.arpa';
    domain.maxLength = 254;
    const ip = document.createElement('input');
    ip.value = record.ip ?? '';
    ip.placeholder = '192.168.5.10';
    ip.maxLength = 45;
    for (const input of [domain, ip]) {
      input.required = true;
      input.autocapitalize = 'off';
      input.autocomplete = 'off';
      input.spellcheck = false;
    }
    const remove = actionButton('删除');
    remove.addEventListener('click', () => {
      row.remove();
      entries.delete(row);
      empty.hidden = entries.size !== 0;
      add.disabled = false;
    });
    const test = actionButton('测试');
    test.disabled = !record.domain;
    domain.addEventListener('input', () => { test.disabled = domain.value !== row.domain; });
    test.addEventListener('click', async () => {
      fields.disabled = true;
      result.textContent = '正在查询热点 DNS';
      try {
        const data = await (await post('hosts', {action:'test', domain:domain.value})).json();
        const addresses = data.addresses.join('、') || '无地址';
        result.textContent = data.domain + ' · ' + data.server + ' 返回 ' + addresses +
          (data.matched ? ' · 与已保存的映射一致' : ' · 与已保存的映射不一致');
      } catch (error) {
        result.textContent = error.message;
      } finally {
        fields.disabled = false;
      }
    });
    const rowActions = document.createElement('div');
    rowActions.className = 'zte-host-row-actions';
    rowActions.append(test, remove);
    row.append(field('域名', domain), field('IP 地址', ip), rowActions);
    row.domain = record.domain;
    entries.set(row, {domain, ip, test});
    return row;
  }

  function populate(data, saved = false) {
    const config = JSON.stringify(data.records.map(({domain, ip}) => ({domain, ip})));
    if (saved || baseline === undefined || baseline === JSON.stringify(values())) {
      revision = data.revision;
      baseline = config;
      if (config !== JSON.stringify(values()) || Array.from(rules.children).some(row => !row.dataset.refreshKey)) {
        for (const row of rules.children) {
          const {domain} = entries.get(row);
          if (saved || !row.dataset.refreshKey) row.dataset.refreshKey = domain.value.trim().toLowerCase();
        }
        syncList(rules, data.records, record => record.domain, createRule, (row, record) => {
          const {domain, ip, test} = entries.get(row);
          row.domain = record.domain;
          syncValue(domain, record.domain, true);
          syncValue(ip, record.ip, true);
          test.disabled = false;
        });
        for (const row of entries.keys()) if (!row.isConnected) entries.delete(row);
      }
    }
    empty.hidden = rules.childElementCount !== 0;
    add.disabled = entries.size >= 96;
    setText(status, data.active ? '已加载域名映射' + (data.gateway ? ' · 热点 DNS ' + data.gateway : '') : data.mounted
      ? '热点 DNS 尚未加载映射，开启或重启热点后生效'
      : '首次安装或升级后，重启设备将加载映射');
  }
  add.addEventListener('click', () => {
    const row = createRule();
    rules.append(row);
    empty.hidden = true;
    add.disabled = entries.size >= 96;
    entries.get(row).domain.focus();
  });
  form.addEventListener('submit', async event => {
    event.preventDefault();
    event.stopPropagation();
    saving = fields.disabled = true;
    showSaveResult(result, 'pending');
    try {
      const data = await (await post('hosts', {action:'save', revision, records:values()})).json();
      populate(data, true);
      showSaveResult(result, 'success', data.active ? '' : '等待热点 DNS 加载');
    } catch (error) {
      showSaveResult(result, 'error', error);
    } finally {
      saving = fields.disabled = false;
    }
  });
  fields.append(empty, rules, actions);
  form.append(fields, result);
  content.append(status, form);
  tip(content, '已在公网解析的域名也可映射，填写客户端实际访问的完整域名。客户端须查询 U30 Air 的热点 DNS，浏览器加密 DNS、代理或手动指定的公共 DNS 可能绕过映射。映射到热点网关后，可用 http://域名:8899/ 打开 ZTE-U30Air-Tool。');
  readCard(card, 'hosts', data => {
    if (saving) return;
    populate(data);
    fields.disabled = false;
  }, status);
  return card;
}

function mountWifiShare(page) {
  const form = page.querySelector('form[data-submit="save-wifi"]');
  if (!password || !form || page.querySelector('#zte-wifi-qr')) return;
  const section = document.createElement('section');
  section.id = 'zte-wifi-qr';
  const title = document.createElement('h3');
  title.textContent = '热点二维码';
  const image = document.createElement('img');
  image.alt = '加入当前 Wi-Fi 热点的二维码';
  image.width = image.height = 156;
  image.hidden = true;
  const status = document.createElement('p');
  status.setAttribute('aria-live', 'polite');
  const refresh = actionButton('刷新');
  refresh.setAttribute('aria-label', '刷新热点二维码');
  const actions = document.createElement('div');
  actions.className = 'zte-wifi-qr-actions';
  actions.append(status, refresh);
  const row = document.createElement('div');
  row.className = 'zte-wifi-qr-row';
  row.append(image, actions);
  section.append(title, row);
  const hint = form.parentElement.querySelector('aside.info-panel');
  if (hint) {
    hint.classList.add('zte-wifi-connect');
    const heading = document.createElement('div');
    heading.className = 'zte-wifi-connect-heading';
    const facts = document.createElement('div');
    facts.className = 'zte-wifi-connect-facts';
    heading.append(...hint.querySelectorAll(':scope > .info-icon, :scope > h2'));
    facts.append(...hint.querySelectorAll(':scope > .list-row'));
    hint.prepend(heading);
    hint.append(facts, section);
  } else {
    section.className = 'panel form-panel';
    form.after(section);
  }

  section.refreshQR = registerRefresh(section, async () => {
    if (!section.isConnected || refresh.disabled) return false;
    refresh.disabled = true;
    if (image.hidden) setText(status, '正在读取热点配置');
    try {
      const data = await (await post('wifi/qr')).json();
      const src = 'data:image/png;base64,' + data.image;
      if (image.getAttribute('src') !== src) image.src = src;
      image.hidden = false;
      setText(status, '扫码加入 ' + data.ssid);
      return true;
    } catch (err) {
      setText(status, err.message);
      return false;
    } finally {
      refresh.disabled = false;
    }
  });
  refresh.addEventListener('click', section.refreshQR);
  void section.refreshQR();
}

function showZTEWiFiClientLimit(form, limit) {
  const hint = form.parentElement.querySelector('aside.info-panel');
  if (!hint) return;
  const label = Array.from(hint.querySelectorAll('dt, small, span, p, div')).find(node =>
    node.childElementCount === 0 && ['支持接入上限', '当前接入上限'].includes(node.textContent.trim()));
  if (label?.nextElementSibling) {
    label.textContent = '当前接入上限';
    label.nextElementSibling.textContent = Number.isInteger(limit) ? limit + ' 台' : '读取中';
  }
}

function bindZTEWiFiForm(page) {
  const form = page.querySelector('form[data-submit="save-wifi"]');
  if (!form || form.dataset.zteSave) return;
  const name = form.querySelector('#wifi-name');
  const key = form.querySelector('#wifi-password');
  const encryption = form.querySelector('#wifi-encryption');
  const clients = form.querySelector('#wifi-clients');
  const save = form.querySelector('button[type="submit"]');
  if (!(name && key && encryption && clients && save)) return;
  form.dataset.zteSave = 'true';
  key.required = false;
  key.placeholder = '留空保留现有密码';
  clients.max = '10';
  const feedback = document.createElement('output');
  feedback.setAttribute('aria-live', 'polite');
  feedback.className = 'field-note';
  form.append(feedback);
  const edited = new Set();
  for (const input of [name, key, encryption, clients]) {
    input.addEventListener('input', () => edited.add(input));
    input.addEventListener('change', () => edited.add(input));
  }
  const load = async () => {
    const details = await (await post('wifi/details')).json();
    if (!form.isConnected) return;
    page.zteWiFiDetails = details;
    for (const [input, value] of [[name,details.ssid],[key,details.password],[encryption,details.encryption],[clients,details.maxClients]]) {
      if (edited.has(input) || value == null) continue;
      input.value = String(value);
      syncPickers.get(input)?.();
    }
    showZTEWiFiClientLimit(form, details.maxClients);
    mountZTEWiFiDetails(page, details);
  };
  form.zteRefresh = () => { edited.clear(); return load(); };
  void registerRefresh(form, () => load().catch(error => { feedback.textContent = error.message; }))();
  form.addEventListener('submit', async event => {
    event.preventDefault();
    event.stopImmediatePropagation();
    save.disabled = true;
    showSaveResult(feedback, 'pending');
    try {
      await post('stock/set', { cmd:102, wifi_name:name.value, wifi_pwd:key.value,
        encryption:encryption.value, ap_max_clients:clients.valueAsNumber });
      edited.clear();
      await load();
      showSaveResult(feedback, 'success', '热点设置已通过回读');
      void page.querySelector('#zte-wifi-qr')?.refreshQR();
      void dataRefreshers.get(page.querySelector('#zte-wifi-repeater'))?.();
    } catch (error) {
      showSaveResult(feedback, 'error', error);
    } finally {
      save.disabled = false;
    }
  }, true);
}

function mountZTEWiFiDetails(page, state) {
  const add = (id, build) => {
    const detail = page.querySelector('#advanced-' + id + ' > .advanced-content');
    if (!detail) return;
    if (!detail.zteUpdate) {
      detail.dataset.refreshContent = 'custom';
      detail.zteUpdate = build(detail);
    }
    detail.zteUpdate?.(state);
  };
  const controls = (form, controls, submit) => {
    const fields = document.createElement('div');
    fields.className = 'advanced-fields';
    fields.append(...controls);
    const actions = document.createElement('div');
    actions.className = 'advanced-actions';
    const save = actionButton('保存设置');
    const feedback = document.createElement('output');
    feedback.setAttribute('aria-live', 'polite');
    actions.append(save, feedback);
    form.replaceChildren(fields, actions);
    save.addEventListener('click', async () => {
      save.disabled = true;
      showSaveResult(feedback, 'pending');
      try { await submit(); showSaveResult(feedback, 'success', '设置已通过回读'); }
      catch (error) { showSaveResult(feedback, 'error', error); }
      finally { save.disabled = false; }
    });
    return {actions, save, feedback};
  };
  add('wifi-radio', content => {
    const band = document.createElement('select');
    band.id = 'zte-wifi-band';
    band.append(new Option('2.4 GHz','1'),new Option('5 GHz','2'));
    band.value = state.band;
    const channel = document.createElement('select');
    channel.id = 'zte-wifi-channel';
    const width = document.createElement('input');
    const mode = document.createElement('input');
    width.readOnly = mode.readOnly = true;
    let active = state;
    let radioBusy = false;
    const start = actionButton('开启热点');
    const restart = actionButton('重启热点');
    const stop = actionButton('关闭热点');
    const buttons = document.createElement('div');
    buttons.className = 'zte-wifi-radio-buttons';
    const note = document.createElement('p');
    note.className = 'hint zte-wifi-radio-note';
    const showActions = () => {
      const native = String(active.enabled) === '1';
      const relay = page.zteRepeaterState?.enabled === true;
      const uplink = page.zteUplinkState;
      const joining = uplink?.enabled === true && uplink.connected !== true;
      start.hidden = native || relay;
      start.disabled = radioBusy || joining;
      restart.hidden = !native;
      stop.hidden = !native && !relay;
      setText(stop, relay ? '关闭中继' : '关闭热点');
      restart.disabled = stop.disabled = radioBusy;
      save.disabled = radioBusy || !native;
      setText(note, relay ? '中继沿用上联的信道，配置可在 Wi‑Fi 中继卡片查看。' :
        uplink?.connected === true ? '上联在线时，开启热点会启动同信道中继。' :
        joining ? '请先连接上联以开启中继，或关闭上联以开启普通热点。' :
        active.channelChoices?.length ? '切换频段或信道时，热点会短暂断开。B14 驱动自动决定带宽，页面显示协商后的实际值。' :
        '带宽由 B14 驱动自动决定。固定信道需要已启用的 Wi‑Fi 框架补丁。');
    };
    const refreshChoice = select => {
      const trigger = content.querySelector('#choice-trigger-' + select.id);
      if (!trigger) return;
      trigger.disabled = select.disabled;
      const label = trigger.querySelector('.select-value');
      if (label) setText(label, select.selectedOptions[0]?.text || '请选择');
    };
    const channels = (force = false) => {
      const choices = band.value === '2' ? active.channelChoices || [] : [];
      const current = String(active.channel || '');
      const allowKeep = !choices.some(choice => String(choice) === current && band.value === String(active.band));
      syncOptions(channel, [...(allowKeep ? [new Option(band.value === String(active.band) && current ? current : '保持原设置','')] : []),
        ...choices.map(choice => new Option(String(choice),String(choice)))]);
      syncValue(channel, allowKeep ? '' : current, force);
      channel.disabled = choices.length === 0;
      refreshChoice(channel);
    };
    const show = (data, force = false) => {
      active = data;
      syncValue(band, data.band, force);
      refreshChoice(band);
      channels(force);
      const running = String(data.enabled) === '1';
      width.value = running ? (data.actualWidth ? data.actualWidth + ' MHz' : '读取中') : '热点未开启';
      mode.value = running ? ({1:'传统 802.11',4:'Wi-Fi 4 · 802.11n',5:'Wi-Fi 5 · 802.11ac',6:'Wi-Fi 6 · 802.11ax'}[data.actualStandard] ||
        '读取中') : '热点未开启';
      showActions();
    };
    const fields = [field('频段',band),field('信道',channel),field('实际带宽',width),field('无线模式',mode)];
    const {actions, save, feedback} = controls(content, fields, async () => {
      const body = await (await post('stock/set', {cmd:147,band:band.value,channel:channel.value}, 80000)).json();
      show(body, true);
      const form = page.querySelector('form[data-submit="save-wifi"]');
      await form?.zteRefresh?.();
      void page.querySelector('#zte-wifi-qr')?.refreshQR();
    });
    buttons.append(save, start, restart, stop);
    actions.classList.add('zte-wifi-radio-toolbar');
    actions.prepend(buttons, note);
    page.syncZTERadioActions = showActions;
    for (const [button, action] of [[start,'start'],[stop,'stop'],[restart,'restart']]) {
      button.addEventListener('click', async () => {
        radioBusy = true;
        showActions();
        setText(feedback, '正在切换无线连接');
        try {
          const result = await (await post('wifi/hotspot', {action}, 42000)).json();
          active = {...active, enabled:result.mode === 'hotspot' ? '1' : '0'};
          page.zteWiFiDetails = active;
          page.zteRepeaterState = {enabled:result.mode === 'repeater'};
          show(active);
          setText(feedback, {hotspot:'普通热点已开启', repeater:'中继已开启', off:'热点已关闭'}[result.mode]);
        } catch (error) {
          setText(feedback, error.message);
        } finally {
          radioBusy = false;
          showActions();
          refreshPageData(page);
        }
      });
    }
    band.addEventListener('change', () => channels(true));
    return show;
  });
  add('wifi-security', content => {
    const broadcast = document.createElement('input');
    broadcast.type = 'checkbox';
    const isolation = document.createElement('input');
    isolation.type = 'checkbox';
    controls(content, [switchRow('广播 Wi-Fi 名称', broadcast),switchRow('客户端隔离', isolation)], async () => {
      if (broadcast.disabled) throw new Error('未能读取原厂广播状态');
      const fields = {cmd:120,wifihide:broadcast.checked ? 0 : 1};
      if (!isolation.disabled) fields.ap_isolate = isolation.checked ? 1 : 0;
      await post('stock/set', fields);
      await page.querySelector('form[data-submit="save-wifi"]')?.zteRefresh?.();
    });
    if (!state.isolationWritable) tip(content, typeof state.isolate === 'boolean'
      ? '客户端隔离显示热点当前设置。原厂接口尚未确认支持修改。' : '正在读取客户端隔离状态。');
    return data => {
      syncValue(broadcast, data.hidden === false);
      broadcast.disabled = typeof data.hidden !== 'boolean';
      syncValue(isolation, data.isolate === true);
      isolation.disabled = !data.isolationWritable;
    };
  });
  add('wifi-power', content => {
    content.classList.add('zte-wifi-power-controls');
    const standby = document.createElement('select');
    standby.append(...[0,5,10,20,30,60,120].map(value => new Option(value === 0 ? '始终开启' : value + ' 分钟', value)));
    const {feedback} = controls(content, [field('无设备连接时休眠', themedSelect(standby,'选择休眠时间'))], async () => {
      if (!standby.value) throw new Error('未能读取原厂休眠时间');
      const saved = await (await post('stock/set', {cmd:107,no_conn_dormancy:standby.value})).json();
      updatePowerHint(saved);
    });
    content.append(feedback);
    const powerHint = tip(content, '外部供电时暂停热点休眠，恢复电池供电后按此设置执行。');
    function updatePowerHint(data) {
      setText(powerHint, data.standbyPaused === true
        ? '外部供电中，热点休眠已暂停。'
        : '外部供电时暂停热点休眠，恢复电池供电后按此设置执行。');
    }
    return data => {
      syncValue(standby, data.standby);
      standby.disabled = data.standby == null || data.standby === '';
      syncPickers.get(standby)?.();
      updatePowerHint(data);
    };
  });
}

function mountZTENFC(page) {
  const settings = page.querySelector('form[data-submit="save-wifi"]');
  if (!settings || page.querySelector('#zte-wifi-nfc')) return;
  const hint = settings.parentElement.querySelector('aside.info-panel') || page.querySelector('#zte-wifi-qr');
  if (!hint) return;
  const toggle = document.createElement('input');
  toggle.type = 'checkbox';
  toggle.setAttribute('role', 'switch');
  toggle.disabled = true;
  const status = document.createElement('output');
  status.setAttribute('aria-live', 'polite');
  const refresh = actionButton('刷新');
  refresh.setAttribute('aria-label', '刷新 NFC 状态');
  const actions = document.createElement('div');
  actions.className = 'zte-wifi-nfc-actions';
  actions.append(switchRow('开启 NFC', toggle), status, refresh);
  const section = workspaceSection('NFC 碰一碰连网', actions);
  section.id = 'zte-wifi-nfc';
  let enabled = false;
  tip(section, '热点开启后，将已开启 NFC 的安卓手机靠近机身 NFC 感应区，按手机提示加入热点。');
  async function load(fields = {}) {
    toggle.disabled = refresh.disabled = true;
    try {
      const state = await (await post('wifi/nfc', fields)).json();
      toggle.checked = enabled = state.enabled;
      toggle.disabled = !state.supported;
      status.textContent = state.supported ? (enabled ? '已开启' : '已关闭') : '正在读取 NFC 状态';
    } catch (error) {
      toggle.checked = enabled;
      status.textContent = error.message;
    } finally {
      refresh.disabled = false;
    }
  }
  toggle.addEventListener('change', () => void load({enabled:toggle.checked}));
  const refreshNFC = registerRefresh(section, () => refresh.disabled ? undefined : load());
  refresh.addEventListener('click', refreshNFC);
  hint.append(section);
  void refreshNFC();
}

function mountZTEAccessControl(page) {
  if (!page.querySelector('#wifi-password') || page.querySelector('#zte-wifi-access')) return;
  const stack = page.querySelector('.advanced-stack');
  if (!stack) return;
  const original = stack.querySelector('#advanced-mac');
  const card = original || block('设备访问控制', 'zte-wifi-access');
  card.id = 'zte-wifi-access';
  const content = card.querySelector('.advanced-content');
  if (!content) return;
  const mode = document.createElement('select');
  mode.append(new Option('关闭访问控制', '0'), new Option('仅允许名单设备', '1'), new Option('阻止名单设备', '2'));
  const target = document.createElement('select');
  target.append(new Option('阻止名单', 'black'), new Option('允许名单', 'white'));
  const mac = document.createElement('input');
  mac.placeholder = '00:00:00:00:00:00';
  const name = document.createElement('input');
  name.maxLength = 64;
  const apply = actionButton('应用模式');
  const add = actionButton('加入名单');
  const feedback = document.createElement('output');
  feedback.setAttribute('aria-live', 'polite');
  const entries = document.createElement('div');
  const fields = document.createElement('div');
  fields.className = 'advanced-fields';
  fields.append(field('访问模式', themedSelect(mode,'选择访问模式')), field('名单', themedSelect(target,'选择名单')),
    field('设备 MAC', mac), field('设备名称', name));
  const actions = document.createElement('div');
  actions.className = 'advanced-actions';
  actions.append(apply, add, feedback);
  content.dataset.refreshContent = 'custom';
  content.replaceChildren(fields, actions, entries);
  if (!original) stack.append(card);
  let busy = false;
  const update = async (input = {}) => {
    if (busy) return;
    busy = true;
    if (input.action) showSaveResult(feedback, 'pending');
    for (const button of [apply, add, ...entries.querySelectorAll('button')]) button.disabled = true;
    try {
      const view = await (await post('wifi/access', input)).json();
      syncValue(mode, view.mode, input.action === 'mode');
      syncPickers.get(mode)?.();
      const items = [['black','阻止名单'],['white','允许名单']].flatMap(([key, title]) =>
        (view[key] || []).map(entry => ({...entry, key, title})));
      syncList(entries, items, entry => entry.key + ':' + entry.mac, entry => {
          const row = document.createElement('div');
          row.className = 'advanced-actions';
          const label = document.createElement('span');
          const remove = actionButton('移除');
          remove.addEventListener('click', () => void update({ action:'remove', list:entry.key, mac:entry.mac }));
          row.append(label, remove);
          return row;
      }, (row, entry) => setText(row.firstElementChild, [entry.title, entry.name, entry.mac].filter(Boolean).join(' · ')));
      if (input.action) showSaveResult(feedback, 'success', '设备已确认名单生效');
    } catch (error) {
      if (input.action) showSaveResult(feedback, 'error', error);
      else if (!feedback.querySelector('.zte-save-result')) setText(feedback, error.message);
    } finally {
      busy = false;
      for (const button of [apply, add, ...entries.querySelectorAll('button')]) button.disabled = false;
    }
  };
  apply.addEventListener('click', () => void update({ action:'mode', mode:mode.value }));
  add.addEventListener('click', () => void update({ action:'add', list:target.value, name:name.value, mac:mac.value }));
  void registerRefresh(card, () => update())();
}

function applyZTEControlLimits(page) {
  for (const id of ['ddns','firewall','filter-ip','filter-domain','dmz','ports','diagnosis','maintenance','firmware-capabilities']) {
    page.querySelector('#advanced-' + id)?.remove();
  }
  page.querySelector('[data-action="adv:reset"]')?.remove();
  mountZTEPreferredNetwork(page);
  const form = page.querySelector('#form-wifi-radio');
  if (form) {
    for (const el of form.querySelectorAll('input, select, textarea, button')) {
      if (el.matches('[data-action="adv:ap-restart"], [data-action="adv:ap-stop"]')) continue;
      if (el.isConnected && !el.disabled) el.disabled = true;
      if (el.dataset.fixedDisabled !== 'true') el.dataset.fixedDisabled = 'true';
    }
    if (!form.querySelector('.zte-control-note')) {
      const note = document.createElement('p');
      note.className = 'field-note zte-control-note';
      note.textContent = '正在读取中兴无线设置';
      form.append(note);
    }
  }
}

function mountZTEPreferredNetwork(page) {
  const native = page.querySelector('#adv-mobile-networkselection');
  if (!native || !password) return;
  native.closest('label')?.setAttribute('hidden', '');
  const form = native.form;
  if (form.parentElement.querySelector('[data-network-preference]')) return;
  const row = document.createElement('form');
  row.dataset.networkPreference = '';
  row.dataset.zteSave = '';
  const title = document.createElement('label');
  title.htmlFor = 'zte-network-preference';
  title.textContent = '首选网络';
  const select = document.createElement('select');
  for (const [value, label] of [['0','自动 · 5G / 4G / 3G'],['1','4G / 3G'],['4','仅 5G'],['3','5G / 4G'],['5','仅 4G'],['2','仅 3G']]) {
    select.add(new Option(label, value));
  }
  select.value = '';
  select.disabled = true;
  const picker = themedSelect(select, '正在读取');
  picker.querySelector('button').id = title.htmlFor;
  const save = actionButton('保存');
  save.type = 'submit';
  save.className = 'button primary';
  save.disabled = true;
  const status = document.createElement('output');
  row.append(title, picker, save, status);
  form.before(row);
  let current = '', saving = false;
  const show = (value, force = false) => {
    current = value;
    syncValue(select, value, force);
    select.disabled = saving || !current;
    save.disabled = select.disabled || select.value === current;
    syncPickers.get(select)?.();
  };
  const read = registerRefresh(row, async () => {
    if (saving || select.value !== current) return false;
    try {
      const data = await (await post('mobile/settings', {action:'network-preference'})).json();
      if (row.isConnected && !saving && select.value === current) {
        if (!current) setText(status, '');
        show(String(data.networkselection));
      }
    } catch (error) {
      if (!current) showSaveResult(status, 'error', error, '读取');
      return false;
    }
  });
  select.addEventListener('change', () => {
    status.replaceChildren();
    save.disabled = select.value === current;
  });
  row.addEventListener('submit', async event => {
    event.preventDefault();
    if (saving || !current || !select.value || select.value === current) return;
    const requested = select.value;
    saving = true;
    show(current);
    try {
      if (!await confirmAction('保存首选网络？蜂窝连接可能短暂中断。')) return;
      showSaveResult(status, 'pending');
      const data = await (await post('stock/set', {cmd:115, networkselection:requested})).json();
      show(String(data.networkselection), true);
      showSaveResult(status, 'success');
    } catch (error) {
      showSaveResult(status, 'error', error);
    } finally {
      saving = false;
      show(current);
    }
  });
  void read();
}

function zteSettingsCard(page, id, title, collapsible = false) {
  const existing = page.querySelector('#advanced-' + id);
  const stack = page.querySelector('.advanced-stack');
  if ((!existing && !stack) || existing?.dataset.zteEnhanced || page.querySelector('#zte-' + id)) return;
  const card = existing || block(title, id, collapsible);
  if (!existing) card.id = 'zte-' + id;
  card.dataset.zteEnhanced = 'true';
  const heading = card.querySelector('summary, h2');
  if (title && heading) heading.textContent = title;
  if (!existing) stack.append(card);
  const content = card.querySelector('.advanced-content');
  if (content) {
    content.dataset.refreshContent = 'custom';
    content.replaceChildren();
  }
  return content;
}

function zteSettingActions(content, actionsHost = content) {
  const actions = document.createElement('div');
  actions.className = 'advanced-actions';
  const status = document.createElement('output');
  status.setAttribute('aria-live', 'polite');
  actionsHost.append(actions);
  content.append(status);
  const action = (label, submit, saves = false) => {
    const button = actionButton(label);
    button.disabled = true;
    actions.append(button);
    button.addEventListener('click', async () => {
      button.disabled = true;
      if (saves) showSaveResult(status, 'pending', '', typeof saves === 'string' ? saves : '保存');
      try {
        const message = await submit();
        if (message?.pending) showSaveResult(status, 'pending', message.pending, '核对');
        else if (saves && message) showSaveResult(status, 'success', message, typeof saves === 'string' ? saves : '保存');
        else setText(status, message || '');
      } catch (error) {
        if (saves) showSaveResult(status, 'error', error, typeof saves === 'string' ? saves : '保存');
        else setText(status, error.message);
      }
      finally { button.disabled = button.dataset.unavailable === 'true'; }
    });
    return button;
  };
  const available = (button, enabled) => {
    button.dataset.unavailable = String(!enabled);
    button.disabled = !enabled;
  };
  return {action, actions, status, available};
}

function operatorControls(content, networks) {
  content.classList.add('zte-operator-controls');
  const current = document.createElement('p');
  current.className = 'field-note';
  current.hidden = true;
  const row = document.createElement('div');
  row.className = 'zte-operator-row';
  row.append(field('可用运营商', themedSelect(networks, '扫描后选择')));
  content.append(current, row);
  return {current, ...zteSettingActions(content, row)};
}

function mountZTETrafficLimits(page) {
  const content = zteSettingsCard(page, 'traffic', '流量限额');
  if (!content) return;
  content.classList.add('zte-traffic-limit-fields');
  const form = document.createElement('form');
  const fields = document.createElement('fieldset');
  fields.className = 'advanced-fields';
  const actions = document.createElement('div');
  actions.className = 'advanced-actions';
  const save = actionButton('保存设置');
  save.type = 'submit';
  save.disabled = true;
  const feedback = document.createElement('output');
  const periods = [['daily', '每日', 216], ['monthly', '每月', 217]].map(([key, label, cmd]) => {
    const enabled = document.createElement('input');
    enabled.type = 'checkbox';
    enabled.disabled = true;
    const amount = document.createElement('input');
    amount.type = 'number';
    amount.min = '0';
    amount.max = '104857600';
    amount.step = '1';
    amount.className = 'zte-wide-number';
    amount.required = true;
    amount.disabled = true;
    const name = label + '限额';
    fields.append(switchRow(name, enabled), field(label + '额度（MB）', amount));
    return {key, name, cmd, enabled, amount, saved:undefined};
  });
  actions.append(save, feedback);
  form.append(fields, actions);
  content.append(form);
  tip(content, '填写 0 表示不限额。设置正数并开启限额后生效。');
  let saving = false;
  const reflect = (period, mib, force = false) => {
    period.saved = mib;
    period.enabled.disabled = period.amount.disabled = false;
    syncValue(period.enabled, mib > 0, force);
    syncValue(period.amount, mib, force);
  };
  content.updateTrafficLimits = traffic => {
    if (saving) return;
    for (const period of periods) {
      const state = traffic?.[period.key];
      if (state?.unlimited === true) reflect(period, 0);
      else if (state?.limitMB > 0) reflect(period, Math.ceil(state.limitMB));
    }
    save.disabled = periods.every(period => period.saved === undefined);
  };
  form.addEventListener('submit', async event => {
    event.preventDefault();
    event.stopPropagation();
    if (saving) return;
    const changes = periods.filter(period => period.saved !== undefined).map(period => ({
      period, mib:period.enabled.checked ? period.amount.valueAsNumber : 0,
    }));
    const pending = changes.filter(({period, mib}) => mib !== period.saved);
    if (!pending.length) {
      for (const {period, mib} of changes) reflect(period, mib, true);
      showSaveResult(feedback, 'success', '配置已是最新');
      return;
    }
    saving = fields.disabled = save.disabled = true;
    showSaveResult(feedback, 'pending');
    const saved = [];
    try {
      for (const {period, mib} of pending) {
        try {
          const data = await (await post('stock/set', {cmd:period.cmd,
            [period.key + '_package_enable']:mib > 0 ? '1' : '0', [period.key + '_package']:mib})).json();
          const confirmed = data[period.key + '_package'];
          if (confirmed !== mib) throw new Error('设备未确认新限额');
          reflect(period, confirmed, true);
          saved.push(period.name);
        } catch (error) {
          const partial = saved.length ? saved.join('、') + '已保存，' : '';
          throw new Error(partial + period.name + ' · ' + error.message, {cause:error});
        }
      }
      for (const {period, mib} of changes) reflect(period, mib, true);
      showSaveResult(feedback, 'success', pending.map(({period, mib}) =>
        period.name + (mib === 0 ? '已设为不限额' : '已更新')).join('，'));
    } catch (error) {
      showSaveResult(feedback, 'error', error);
    } finally {
      pendingSample?.abort();
      saving = fields.disabled = save.disabled = false;
    }
  });
}

const zteProfileInventory = new Map();

function mountWFCTransport(content, slot, registrationActions, onVerification) {
  const testPanel = document.createElement('div');
  testPanel.className = 'zte-wfc-diagnostics';
  const title = document.createElement('h3');
  title.textContent = 'Wi-Fi Calling 独立通路';
  testPanel.append(title);
  tip(testPanel, '验证隧道检测 SIM 鉴权、IPsec 和运营商 IMS 代理。验证注册通过上联 Wi‑Fi 直连，完成临时 IMS 注册并注销。');
  const profiles = document.createElement('select');
  const name = document.createElement('input');
  name.maxLength = 40;
  const address = document.createElement('input');
  address.placeholder = 'socks5://主机:端口 或 https://主机:端口';
  const username = document.createElement('input');
  const credential = document.createElement('input');
  credential.type = 'password';
  credential.autocomplete = 'new-password';
  const save = actionButton('保存配置');
  const remove = actionButton('删除配置');
  const test = actionButton('检测通路');
  const sim = actionButton('检测 SIM');
  const tunnel = actionButton('验证隧道');
  tunnel.disabled = true;
  const register = actionButton('验证注册');
  register.disabled = true;
  const feedback = document.createElement('output');
  feedback.setAttribute('aria-live', 'polite');
  const registrationFeedback = document.createElement('output');
  registrationFeedback.setAttribute('aria-live', 'polite');
  registrationActions.append(register, registrationFeedback);
  const fields = document.createElement('div');
  fields.className = 'advanced-fields';
  fields.append(field('测试线路', themedSelect(profiles, '选择已保存代理')),
    field('配置名称', name), field('代理地址', address), field('账号', username), field('密码', credential));
  const actions = document.createElement('div');
  actions.className = 'advanced-actions';
  actions.append(save, remove);
  registrationActions.prepend(test, sim, tunnel);
  testPanel.append(fields, actions, feedback, registrationActions);
  content.append(testPanel);

  let saved = {};
  let pending = false;
  let independentTunnel = false;
  const request = async (action, data = {}) =>
    (await post('mobile/wfc-transport', {action, slot:slot.value, ...data},
      ({'test-tunnel':47000, 'test-registration':75000})[action] || 31000)).json();
  const showProfile = () => {
    const profile = saved[profiles.value];
    name.value = profiles.value;
    address.value = profile?.url || '';
    username.value = profile?.username || '';
    credential.value = '';
    credential.placeholder = profile?.passwordSet ? '已保存，留空沿用' : '';
    remove.disabled = pending || !profiles.value;
  };
  const showProfiles = (data, selected) => {
    saved = data.profiles || {};
    if (typeof data.independentTunnel === 'boolean') independentTunnel = data.independentTunnel;
    syncOptions(profiles, [new Option('直连', ''), ...Object.keys(saved).sort().map(name => new Option(name, name))]);
    profiles.value = Object.hasOwn(saved, selected) ? selected : '';
    syncPickers.get(profiles)?.();
    showProfile();
  };
  const run = async work => {
    if (pending) return;
    pending = true;
    for (const el of [save, test, sim, tunnel, register, remove, profiles, name, address, username, credential]) el.disabled = true;
    syncPickers.get(profiles)?.();
    try { await work(); }
    catch (error) { showSaveResult(feedback, 'error', error); }
    finally {
      pending = false;
      for (const el of [save, test, sim, profiles, name, address, username, credential]) el.disabled = false;
      remove.disabled = !profiles.value;
      tunnel.disabled = !independentTunnel;
      register.disabled = !independentTunnel;
      syncPickers.get(profiles)?.();
    }
  };
  profiles.addEventListener('change', showProfile);
  save.addEventListener('click', () => run(async () => {
    const key = name.value.trim();
    showSaveResult(feedback, 'pending');
    showProfiles(await request('save', {name:key, url:address.value, username:username.value,
      proxyPassword:credential.value, keepPassword:key === profiles.value}), key);
    showSaveResult(feedback, 'success');
  }));
  remove.addEventListener('click', () => run(async () => {
    showProfiles(await request('remove', {name:profiles.value}), '');
    showSaveResult(feedback, 'success', '代理配置已删除');
  }));
  test.addEventListener('click', () => run(async () => {
    setText(feedback, '正在验证 ePDG…');
    const data = await request('test', {name:profiles.value});
    const notices = {14:'加密提议不匹配', 17:'需更换密钥交换组', 16390:'网关要求 Cookie 重试'};
    const results = (data.ports || []).map(port => 'UDP ' + port.port + ' ' +
      ({response:'收到 IKE 响应', 'ike-notify':notices[port.notify] || '收到 IKE 通知 ' + port.notify,
        timeout:'发出 ' + ((port.sentIPv4 || 0) + (port.sentIPv6 || 0)) + ' 个请求，未收到有效响应',
        'not-sent':port.error || '请求未发出', 'proxy-error':port.error || '代理连接失败'}[port.state] || '无法读取'));
    feedback.textContent = [wfcUnderlayLabels[data.underlay], data.target, results.join('；')].filter(Boolean).join(' · ');
  }));
  sim.addEventListener('click', () => run(async () => {
    setText(feedback, '正在检测 SIM 应用…');
    const data = await request('sim');
    setText(feedback, [['USIM',data.usim], ['ISIM',data.isim]].map(([app, ready]) => app + (ready ? ' 可访问' : ' 不可访问')).join(' · '));
  }));
  tunnel.addEventListener('click', () => run(async () => {
    const requestedSlot = slot.value;
    showSaveResult(feedback, 'pending', '正在通过所选网络建立独立隧道', '验证');
    try {
      const data = await request('test-tunnel');
      onVerification(requestedSlot, data);
      if (data.sipStatus) {
        showSaveResult(feedback, 'success', 'SIM 鉴权成功 · IPsec 已验证 · IMS 代理响应 ' + data.sipStatus, '验证');
      } else if (data.tunnelEstablished) {
        setText(feedback, 'SIM 鉴权成功 · 隧道已建立 · IMS 代理暂未响应');
      } else {
        const status = data.ikeAuthenticated ? 'SIM 鉴权通过，未完成 IPsec 协商' :
          data.state === 'wifi' ? '所选网络或 ePDG 解析不可用' : '未完成运营商鉴权';
        showSaveResult(feedback, 'error', status + (data.ikeNotify ? ' · IKE 通知 ' + data.ikeNotify : ''), '验证');
      }
    } catch (error) {
      showSaveResult(feedback, 'error', error, '验证');
    }
  }));
  register.addEventListener('click', () => run(async () => {
    const requestedSlot = slot.value;
    showSaveResult(registrationFeedback, 'pending', '与运营商协商 IMS 注册', '验证');
    try {
      const result = await request('test-registration');
      onVerification(requestedSlot, result);
      if (requestedSlot !== slot.value) {
        setText(registrationFeedback, '');
        return;
      }
      const saved = result.verificationSaveFailed ? ' · 验证记录保存失败' : '';
      if (result.imsBinding && result.imsDeregister === 200) {
        showSaveResult(registrationFeedback, 'success', 'IMS 注册及注销均成功' + saved, '验证');
      } else {
        const detail = result.imsBinding ? 'IMS 已注册，注销未确认' :
          result.imsRegister ? '注册响应 ' + result.imsRegister :
          result.imsProtectedTCP ? '安全 TCP 已连通，注册未完成' :
          result.imsAKA ? '鉴权成功，安全 TCP 未连通' :
          result.imsAKASync ? 'SIM 需要鉴权同步' :
          result.imsInitial ? '初始注册响应 ' + result.imsInitial : '未完成 IMS 初始注册';
        showSaveResult(registrationFeedback, 'error', detail + saved, '验证');
      }
    } catch (error) {
      if (requestedSlot === slot.value) showSaveResult(registrationFeedback, 'error', error, '验证');
    }
  }));
  slot.addEventListener('change', () => setText(registrationFeedback, ''));
  void run(async () => showProfiles(await request('list'), ''));
}

function shortESIMIdentifier(value) {
  return value.length > 12 ? value.slice(0,6) + '…' + value.slice(-6) : value;
}

function esimEIDOptions(cards) {
  const reserved = new Set(cards.map(card => card.se).filter(Boolean));
  let next = 1;
  return cards.map(card => {
    let se = card.se;
    if (!se) {
      while (reserved.has(next)) next++;
      se = next++;
    }
    return new Option('SE' + se + ' · ' + shortESIMIdentifier(card.eid), card.eid);
  });
}

function esimProfileName(profile) {
  return [profile.nickname, profile.name, profile.provider]
    .find(value => value?.trim())?.trim() || '未命名 Profile';
}

function esimProfileState(profile, activeICCID) {
  return profile.iccid === activeICCID ? '当前使用' :
    ({enabled:'已启用',disabled:'未启用'})[profile.state] || '';
}

function esimProfileOptions(profiles, activeICCID) {
  return profiles.map(profile => {
    const suffix = [profile.iccid.slice(-6), esimProfileState(profile, activeICCID)].filter(Boolean).join(' · ');
    const option = new Option(suffix, profile.iccid);
    option.label = esimProfileName(profile);
    return option;
  });
}

function confirmProfileAction(action, profile, eid) {
  const message = {
    enable:'将启用以下 eSIM Profile。',
    disable:'将停用以下 eSIM Profile。',
    delete:'将永久删除以下 eSIM Profile。',
  }[action];
  return confirmAction(message, [
    ['Profile', esimProfileName(profile)], ['ICCID', profile.iccid], ['EID', shortESIMIdentifier(eid)],
  ]);
}

async function writeESIMNotification(fields, timeout) {
  const requestID = Array.from(crypto.getRandomValues(new Uint8Array(16)), byte => byte.toString(16).padStart(2, '0')).join('');
  try {
    return await (await post('esim', {...fields, requestID}, timeout)).json();
  } catch (error) {
    if (!['AbortError', 'TimeoutError', 'TypeError', 'SyntaxError'].includes(error.name)) throw error;
    return {notificationResult:'unconfirmed', notice:'操作应答中断。请刷新通知列表核对移除结果'};
  }
}

function esimNotificationEventLabel(event) {
  return ({install:'安装', enable:'启用', disable:'停用', delete:'删除'})[event] || '未知';
}

function esimChipLabels(cards = []) {
  const reserved = new Set(cards.map(card => card.se).filter(Boolean));
  let next = 1;
  const labels = new Map();
  for (const card of cards) {
    if (!card?.eid || labels.has(card.eid)) continue;
    let se = card.se;
    if (!se) {
      while (reserved.has(next)) next++;
      se = next++;
    }
    labels.set(card.eid, 'SE' + se);
  }
  return labels;
}

function openESIMNotificationsDialog({heading, getCards, call}) {
  if (activeESIMNotificationDialog) return;
  const trigger = document.activeElement;
  const route = location.href;
  const dialog = document.createElement('dialog');
  dialog.className = 'zte-esim-notifications-dialog';
  dialog.setAttribute('aria-labelledby', 'zte-esim-notifications-title');

  const header = document.createElement('header');
  const title = document.createElement('h2');
  title.id = 'zte-esim-notifications-title';
  title.tabIndex = -1;
  title.autofocus = true;
  title.textContent = heading || 'eSIM 通知管理';
  const closeBtn = dialogCloseButton(dialog, '关闭 eSIM 通知管理');
  header.append(title, closeBtn);

  const toolbar = document.createElement('div');
  toolbar.className = 'zte-esim-notifications-bar';
  const summary = document.createElement('p');
  summary.className = 'field-note';
  const refreshBtn = actionButton('刷新通知');
  toolbar.append(summary, refreshBtn);

  const feedback = document.createElement('output');
  feedback.className = 'zte-esim-notifications-feedback';
  feedback.setAttribute('aria-live', 'polite');

  const empty = document.createElement('p');
  empty.className = 'zte-esim-notifications-empty';

  const list = document.createElement('ol');
  list.className = 'zte-esim-notification-list';
  list.hidden = true;

  dialog.append(header, toolbar, feedback, empty, list);
  (app || document.body).append(dialog);

  let items = [];
  let partial = false;
  let loading = false;
  let workingKey = '';

  const itemKey = item => [item.eid || '', item.aid || '', item.seqNumber].join(':');
  const findProfileLabel = iccid => {
    if (!iccid) return '';
    for (const card of getCards?.() || []) {
      const matched = (card.profiles || []).find(profile => profile.iccid === iccid);
      if (matched) return esimProfileName(matched);
    }
    return '';
  };

  const render = () => {
    const busy = loading || Boolean(workingKey);
    refreshBtn.disabled = busy;
    closeBtn.disabled = Boolean(workingKey);
    const chipMap = esimChipLabels(getCards?.() || []);
    if (loading && !items.length) {
      setText(summary, '正在读取 eUICC 通知列表…');
      setText(empty, '正在加载通知…');
      empty.hidden = false;
      list.hidden = true;
      return;
    }
    const summaryParts = [items.length ? `共 ${items.length} 条待处理通知` : '当前无待处理通知'];
    if (partial) summaryParts.push('部分 EID 读取未完成');
    setText(summary, summaryParts.join(' · '));
    empty.hidden = items.length > 0;
    list.hidden = items.length === 0;
    if (!items.length) {
      setText(empty, '当前没有可展示的通知');
      list.replaceChildren();
      return;
    }
    syncList(list, items, itemKey, () => {
      const row = document.createElement('li');
      row.className = 'zte-esim-notification-item';
      const head = document.createElement('div');
      head.className = 'zte-esim-notification-head';
      const titleWrap = document.createElement('div');
      titleWrap.className = 'zte-esim-notification-title';
      const seqNode = document.createElement('strong');
      const badge = document.createElement('span');
      badge.className = 'zte-esim-notification-badge';
      const chipTag = document.createElement('span');
      chipTag.className = 'zte-esim-notification-chip';
      titleWrap.append(seqNode, badge, chipTag);
      const actions = document.createElement('div');
      actions.className = 'zte-esim-notification-actions';
      const retryBtn = actionButton('重发');
      const removeBtn = actionButton('移除');
      actions.append(retryBtn, removeBtn);
      head.append(titleWrap, actions);
      const meta = document.createElement('dl');
      meta.className = 'zte-esim-notification-meta';
      row.append(head, meta);
      return row;
    }, (row, item) => {
      const [head, meta] = row.children;
      const [titleWrap, actions] = head.children;
      const [seqNode, badge, chipTag] = titleWrap.children;
      const [retryBtn, removeBtn] = actions.children;
      setText(seqNode, '#' + item.seqNumber);
      const eventName = esimNotificationEventLabel(item.event);
      badge.dataset.event = item.event || 'unknown';
      setText(badge, eventName);
      const sePrefix = chipMap.get(item.eid) || (item.se ? 'SE' + item.se : '');
      const chipText = item.eid ? [sePrefix, shortESIMIdentifier(item.eid)].filter(Boolean).join(' · ') : '';
      setText(chipTag, chipText);
      chipTag.hidden = !chipText;

      const profileName = findProfileLabel(item.iccid);
      renderSIMFacts(meta, [
        ['Profile', profileName],
        ['ICCID', item.iccid, true],
        ['通知地址', item.address || '无通知地址', true],
        ['管理 AID', item.aid, true],
      ]);

      retryBtn.disabled = busy || !item.canRetry;
      retryBtn.onclick = () => void handleAction(item, 'retry');
      removeBtn.disabled = busy;
      removeBtn.onclick = () => void handleAction(item, 'remove');
    });
  };

  const mergeChipNotifications = (eid, aid, updated) => {
    const others = items.filter(entry => !(entry.eid === eid && entry.aid === aid));
    items = [...others, ...(updated || [])].sort((a, b) => Number(b.seqNumber) - Number(a.seqNumber));
  };

  const loadList = async (showFeedback = false) => {
    if (loading || workingKey) return;
    loading = true;
    if (showFeedback) showSaveResult(feedback, 'pending', '', '读取通知');
    render();
    try {
      const result = await call('notification-list', {}, 35000);
      if (!dialog.open) return;
      items = Array.isArray(result.notifications) ? result.notifications : [];
      partial = Boolean(result.partial);
      if (showFeedback) showSaveResult(feedback, 'success', items.length ? `读取到 ${items.length} 条通知` : '当前无待处理通知', '读取通知');
    } catch (error) {
      if (!dialog.open) return;
      showSaveResult(feedback, 'error', error, '读取通知');
    } finally {
      loading = false;
      if (dialog.open) render();
    }
  };

  const handleAction = async (item, kind) => {
    if (loading || workingKey) return;
    const label = kind === 'retry' ? '重发通知' : '移除通知';
    if (kind === 'remove') {
      const facts = [
        ['通知序号', '#' + item.seqNumber],
        ['事件类型', esimNotificationEventLabel(item.event)],
      ];
      if (item.iccid) facts.push(['ICCID', item.iccid]);
      if (item.address) facts.push(['通知地址', item.address]);
      if (item.eid) facts.push(['EID', shortESIMIdentifier(item.eid)]);
      const ok = await confirmAction('将从 eUICC 卡片移除这条通知记录。移除后无法再向运营商重发该通知。', facts);
      if (!ok || !dialog.open) return;
    }
    workingKey = itemKey(item);
    showSaveResult(feedback, 'pending', '#' + item.seqNumber, label);
    render();
    try {
      const params = {seqNumber:item.seqNumber, aid:item.aid, eid:item.eid};
      const result = kind === 'remove'
        ? await call('notification-remove', {...params, confirmed:true}, 75000, true)
        : await call('notification-retry', params, 75000);
      if (!dialog.open) return;
      if (result.notificationResult === 'unconfirmed') {
        showSaveResult(feedback, 'warning', result.notice, label);
      } else {
        if (Array.isArray(result.notifications)) {
          mergeChipNotifications(item.eid, item.aid, result.notifications);
        }
        showSaveResult(feedback, 'success', result.notice || (kind === 'retry' ? '通知已重新发送' : '已移除通知'), label);
      }
    } catch (error) {
      if (!dialog.open) return;
      showSaveResult(feedback, 'error', error, label);
    } finally {
      workingKey = '';
      if (dialog.open) render();
    }
  };

  refreshBtn.addEventListener('click', () => void loadList(true));
  dialog.addEventListener('cancel', event => {
    if (workingKey) event.preventDefault();
  });
  dialog.addEventListener('click', event => {
    if (event.target !== dialog || workingKey) return;
    const {left, right, top, bottom} = dialog.getBoundingClientRect();
    if (event.clientX < left || event.clientX > right || event.clientY < top || event.clientY > bottom) dialog.close();
  });
  const dismiss = () => { if (dialog.open && !workingKey) dialog.close(); };
  window.addEventListener('popstate', dismiss);
  window.addEventListener('hashchange', dismiss);
  dialog.addEventListener('close', () => {
    window.removeEventListener('popstate', dismiss);
    window.removeEventListener('hashchange', dismiss);
    if (activeESIMNotificationDialog === dialog) activeESIMNotificationDialog = undefined;
    dialog.remove();
    if (trigger?.isConnected && location.href === route) trigger.focus({preventScroll:true});
    queueMicrotask(resumeDeferredRefreshes);
  }, {once:true});

  activeESIMNotificationDialog = dialog;
  dialog.returnFocus = trigger;
  dialog.showModal();
  if (document.activeElement !== title) title.focus({preventScroll:true});
  void loadList(false);
}

async function writeESIMProfile(fields, timeout) {
  const requestID = Array.from(crypto.getRandomValues(new Uint8Array(16)), byte => byte.toString(16).padStart(2, '0')).join('');
  try {
    return await (await post('esim', {...fields, requestID}, timeout)).json();
  } catch (error) {
    if (!['AbortError', 'TimeoutError', 'TypeError', 'SyntaxError'].includes(error.name)) throw error;
    return {profileResult:'unconfirmed', notice:fields.action==='download' ?
      '操作应答中断。请先刷新 Profile 列表核对，避免重复提交激活码' :
      '操作应答中断。请先刷新 Profile 列表核对删除结果'};
  }
}

function updateESIMProfileReadback(card, result) {
  if (!card || !Array.isArray(result.profiles)) return;
  const previous = new Map((card.profiles || []).map(profile => [profile.iccid, profile]));
  card.profiles = result.profiles.map(profile => ({
    ...profile, phoneNumber:previous.get(profile.iccid)?.phoneNumber,
    sizeBytes:profile.sizeBytes ?? previous.get(profile.iccid)?.sizeBytes,
  }));
}

function renderSIMFacts(node, fields) {
  const values = fields.filter(([,v]) => v !== undefined && v !== null && v !== '');
  syncList(node, values, ([label]) => label, () => {
    const pair = document.createElement('div');
    pair.append(document.createElement('dt'),document.createElement('dd'));
    return pair;
  }, (pair,[label,value,identifier]) => {
    pair.classList.toggle('zte-sim-identifier', Boolean(identifier));
    setText(pair.firstChild,label);
    setText(pair.lastChild,value);
  });
}

function renderESIMDirectory(container, inventory, sim, selectedEID, selectedICCID) {
  const cards = inventory?.cards || [];
  const selected = cards.find(card => card.eid === selectedEID);
  const active = inventory?.iccid;
  container.className='zte-euicc-directory';
  container.hidden=!selected;
  syncList(container,selected ? [selected] : [],card=>card.eid,()=>{
    const group=document.createElement('div');
    group.className='zte-sim-detail-panels';
    const note=document.createElement('p');
    note.className='field-note';
    group.append(workspaceSection('EID 详情', document.createElement('dl'), note), document.createElement('div'));
    return group;
  },(group,card)=>{
    const [chip,list]=group.children;
    const [,info,note]=chip.children;
    list.hidden = !selectedICCID;
    const data=card.details || {}, resource=data.extCardResource || {};
    const rows=card.profiles || [];
    const kilobytes = n => Number.isSafeInteger(n) && n >= 0 ? (n / 1024).toLocaleString(undefined, {maximumFractionDigits:3}) + ' KB' : '';
    renderSIMFacts(info,[['EID',card.eid,true],['管理 AID',card.aid,true],
      ['状态',card.eid===inventory.activeEid?'当前使用':undefined],
      ['Profile 数量',Array.isArray(card.profiles)?rows.length:undefined],
      ['芯片平台',data.platformLabel],['芯片类别',data.euiccCategory],['芯片固件',data.euiccFirmwareVer],
      ['Profile 规范版本',data.profileVersion],['规范版本号（SVN）',data.svn],['GlobalPlatform',data.globalplatformVersion],
      ['已安装应用数',resource.installedApplication],['剩余非易失存储',kilobytes(resource.freeNonVolatileMemory)],
      ['剩余易失存储',kilobytes(resource.freeVolatileMemory)],['SAS 认证号',data.sasAcreditationNumber],
      ['默认 SM-DP+',data.defaultDpAddress],['根 SM-DS',data.rootDsAddress],
      ['RSP 能力',data.rspCapability?.join('、')],['UICC 能力',data.uiccCapability?.join('、')]]);
    setText(note,card.error || '');
    note.hidden=!card.error;
    syncList(list,rows.filter(row => row.iccid === selectedICCID),row=>row.iccid,()=>{
      return workspaceSection('Profile 详情', document.createElement('dl'));
    },(profile,row)=>{
      const current=card.eid===inventory.activeEid && row.iccid===active;
      const live=current && sim?.iccid===active ? sim : null;
      renderSIMFacts(profile.lastChild,[['ICCID',row.iccid,true],['应用 AID',row.applicationAid,true],['状态',esimProfileState(row, current ? active : undefined) || row.state || '读取中'],
        ['空间占用',kilobytes(row.sizeBytes) || '暂无数据'],
        ['服务提供商',row.provider],['配置名称',row.name],['昵称',row.nickname],
        ['配置类型',({operational:'运营',provisioning:'开通',test:'测试'})[row.class] || row.class],
        ['手机号码',row.phoneNumber || live?.phone || live?.phoneNumber],
        ['IMSI',live?.imsi,true],['驻网状态',live && simRegistration(live)]]);
    });
  });
}

function cellLockControls(content, write, external = false) {
  const rat = document.createElement('select');
  rat.append(new Option('4G LTE', '7'));
  if (!external) rat.add(new Option('5G NR', '11'));
  const channel = document.createElement('input');
  channel.type = 'number'; channel.min = '0';
  channel.className = 'zte-wide-number';
  const pci = document.createElement('input');
  pci.type = 'number'; pci.min = '0';
  const neighbor = document.createElement('select');
  const fields = document.createElement('div');
  fields.className = 'advanced-fields zte-cell-fields';
  fields.append(field('附近小区',themedSelect(neighbor,'手动输入或选择')),field('网络类型',themedSelect(rat,'选择网络')),
    field('ARFCN',channel),field('PCI',pci));
  content.append(fields);

  const {action,status,available} = zteSettingActions(content);
  let ready = false, busy = false, neighbors = new Map();
  neighbor.onchange = () => {
    const item = neighbors.get(neighbor.value);
    if (!item) return;
    channel.value = item.earfcn;
    pci.value = item.pci;
    if (item.rat) {
      rat.value = item.rat;
      syncPickers.get(rat)?.();
    }
  };
  function render(state, usable = true, force = false) {
    if (busy && !force) return;
    ready = usable;
    neighbors = new Map((state.neighbors || []).map(item => [[item.rat,item.earfcn,item.pci].join(':'), item]));
    syncOptions(neighbor, [new Option('手动输入',''),...Array.from(neighbors, ([key,item]) =>
      new Option([item.band && 'Band '+item.band,'ARFCN '+item.earfcn,'PCI '+item.pci,
        item.rsrp != null && item.rsrp !== '' && item.rsrp+' dBm'].filter(Boolean).join(' · '),key))]);
    const locked = state.lock === '1';
    const count = state.locked_cell_info?.length;
    setText(status, usable ? locked ? '已保存锁定条目' + (count ? ' · ' + count + ' 条' : '') : '当前未锁定' : '正在读取小区锁定');
    syncValue(rat, locked ? state.rat || '7' : '7', force);
    syncValue(channel, locked ? state.arfcn : '', force);
    syncValue(pci, locked ? state.cellid : '', force);
    syncControls();
  }
  function syncControls() {
    for (const field of [neighbor,rat,channel,pci]) field.disabled = !ready || busy;
    syncPickers.get(neighbor)?.();
    syncPickers.get(rat)?.();
    available(lock, ready && !busy);
    available(unlock, ready && !busy);
  }
  async function apply(values) {
    busy = true;
    syncControls();
    try {
      render(await write(values), true, true);
      return values.lock ? '已确认锁定条目' : '已清除锁定条目';
    } finally {
      busy = false;
      syncControls();
    }
  }
  const lock = action('保存锁定', async () => {
    if (!channel.value || !pci.value) throw new Error('请填写 ARFCN 和 PCI');
    const values = {lock:1, rat:rat.value, arfcn:channel.value, cellid:pci.value};
    if (external && !await confirmAction('应用扩展设备的小区锁定？')) return '';
    return apply(values);
  }, true);
  const unlock = action('解除锁定', () => apply({lock:0}), true);
  syncControls();
  return {render, status};
}

function simPINControls(content, submit, external = false) {
  const row = document.createElement('div');
  row.className = 'zte-pin-row';
  const labels = ['当前 PIN', '新 PIN', '确认 PIN', ...(external ? ['PUK'] : [])];
  const inputs = labels.map(label => {
    const input = document.createElement('input');
    input.type = 'password';
    input.inputMode = 'numeric';
    input.maxLength = 8;
    input.autocomplete = 'off';
    row.append(field(label, input));
    return input;
  });
  const [pin, next, confirm, puk] = inputs;
  const toggle = actionButton('开启保护');
  const change = actionButton('修改 PIN');
  const actions = document.createElement('div');
  actions.className = 'advanced-actions';
  actions.append(toggle, change);
  row.append(actions);
  const status = document.createElement('output');
  status.className = 'zte-pin-status';
  status.setAttribute('aria-live', 'polite');
  content.classList.add('zte-pin-controls');
  content.append(row, status);

  let state = {}, busy = false;
  const label = () => state.state === 'PIN_REQUIRED' ? '解锁' : state.state === 'PUK_REQUIRED' && external
    ? '解除 PUK' : state.enabled ? '关闭保护' : '开启保护';
  function render(current, showStatus = !busy) {
    state = current;
    const ready = ['READY','LOADED'].includes(state.state);
    const locked = state.state === 'PIN_REQUIRED';
    const blocked = external && state.state === 'PUK_REQUIRED';
    pin.parentElement.hidden = blocked;
    next.parentElement.hidden = confirm.parentElement.hidden = locked;
    if (puk) {
      const field = puk.parentElement;
      field.hidden = !blocked;
      if (blocked && field !== row.firstElementChild) row.prepend(field);
      if (!blocked && field.nextElementSibling !== actions) actions.before(field);
    }
    change.hidden = blocked;
    setText(toggle, label());
    toggle.dataset.actionTone = blocked || locked ? 'blue' : state.enabled ? 'orange' : 'green';
    const hasAttempts = count => Number.isInteger(count) ? count > 0 : external && count === undefined;
    toggle.disabled = busy || !(blocked ? hasAttempts(state.pukAttempts) : hasAttempts(state.attempts) &&
      (locked || ready && typeof state.enabled === 'boolean'));
    change.disabled = busy || !ready || !hasAttempts(state.attempts);
    if (showStatus) {
      const names = {LOADED:'SIM 已就绪',READY:'SIM 已就绪',PIN_REQUIRED:'等待 PIN 解锁',PUK_REQUIRED:'需要 PUK',ABSENT:'未检测到 SIM'};
      setText(status, [names[state.state], typeof state.enabled === 'boolean' ? (state.enabled ? 'PIN 保护已开启' : 'PIN 保护已关闭') : '',
        Number.isInteger(blocked ? state.pukAttempts : state.attempts) ? '剩余 ' + (blocked ? state.pukAttempts : state.attempts) + ' 次' : ''].filter(Boolean).join(' · '));
    }
  }
  async function write(action, title) {
    if (busy) return;
    const values = {pin:pin.value, nextPin:next.value, confirmPin:confirm.value};
    if (action === 'puk') values.puk = puk.value;
    const changing = action === 'pin-change' || action === 'puk';
    if (action === 'puk' ? !/^\d{8}$/.test(values.puk) : !/^\d{4,8}$/.test(values.pin)) {
      showSaveResult(status, 'error', action === 'puk' ? '请输入 8 位 PUK' : 'PIN 应为 4 至 8 位数字', title);
      return;
    }
    if (changing && (!/^\d{4,8}$/.test(values.nextPin) || values.nextPin !== values.confirmPin)) {
      showSaveResult(status, 'error', '新 PIN 须为 4 至 8 位数字且两次输入一致', title);
      return;
    }
    if (external && action !== 'pin-unlock' && !await confirmAction('确认对扩展设备 SIM ' + title + '？')) return;
    if (busy || !content.isConnected) return;
    busy = true;
    inputs.forEach(input => { input.value = ''; input.disabled = true; });
    render(state);
    showSaveResult(status, 'pending', '', title);
    try {
      const updated = await submit(action, values);
      render(updated, true);
      showSaveResult(status, 'success', status.textContent, title);
    } catch (error) {
      showSaveResult(status, 'error', error, title);
    } finally {
      busy = false;
      inputs.forEach(input => { input.disabled = false; });
      render(state, false);
    }
  }
  toggle.addEventListener('click', () => void write(state.state === 'PIN_REQUIRED' ? 'pin-unlock'
    : state.state === 'PUK_REQUIRED' ? 'puk' : state.enabled ? 'pin-disable' : 'pin-enable', label()));
  change.addEventListener('click', () => void write('pin-change', '修改 PIN'));
  render({});
  return {render, status};
}

function externalSIMPanel(device) {
  const card = block('SIM 管理', 'external-sim');
  const content = card.querySelector('.advanced-content');
  const details = document.createElement('dl');
  const output = document.createElement('output');
  output.setAttribute('aria-live', 'polite');
  const controls = document.createElement('div');
  controls.className = 'advanced-actions';
  const refresh = actionButton('读取卡片');
  controls.append(refresh,output);
  const settings = document.createElement('div');
  settings.className = 'advanced-fields';
  const profiles = document.createElement('select');
  const eid = document.createElement('select');
  const name = document.createElement('input');
  const code = document.createElement('input');
  code.autocomplete = 'off';
  const confirmation = document.createElement('input');
  confirmation.autocomplete = 'off';
  const pinCard = block('SIM PIN', 'external-pin', true);
  const pinContent = pinCard.querySelector('.advanced-content');
  const pinForm = simPINControls(pinContent, async (action, values) => {
    await request('mobile/settings', action === 'pin-unlock'
      ? {action:'pin', value:values.pin}
      : {action, pin:values.pin, newPIN:values.nextPin, puk:values.puk});
    return externalPINState(await request('mobile/settings'));
  }, true);
  const externalPINState = state => ({
    state:({'SIM PIN':'PIN_REQUIRED', 'SIM PUK':'PUK_REQUIRED', 'NOT INSERTED':'ABSENT'})[state.sim] || state.sim,
    enabled:state.pinLock === '1' ? true : state.pinLock === '0' ? false : undefined,
    attempts:state.pinRemaining === undefined ? undefined : Number(state.pinRemaining),
    pukAttempts:state.pukRemaining === undefined ? undefined : Number(state.pukRemaining),
  });
  const updatePIN = state => pinForm.render(externalPINState(state));
  const commands = document.createElement('div');
  commands.className = 'advanced-actions';
  const choose = (select, options, prior) => {
    syncOptions(select, options);
    if (options.some(option => option.value === prior)) select.value = prior;
    syncPickers.get(select)?.();
  };
  const profileFields=[field('Profile', themedSelect(profiles, '选择 Profile', true)),
    field('Profile 名称', name), field('运营商激活码', code), field('确认码（可选）', confirmation)];
  settings.append(field('EID', themedSelect(eid, '选择 EID', true)), ...profileFields);
  const wfc=actionButton('检测条件');
  const wfcActions=document.createElement('div');
  wfcActions.className='advanced-actions';
  const wfcFeedback=document.createElement('output');
  wfcActions.append(wfc,wfcFeedback);
  const wfcDetails=document.createElement('dl');
  wfcDetails.hidden=true;
  const wfcProxyPanel=externalWFCProxyPanel(device, wfcActions, wfcDetails);
  const directory=document.createElement('div');
  content.append(details,controls,settings,commands,directory);
  settings.hidden = commands.hidden = true;
  let cards = [], busy = false;
  let inventory, simStatus;
  const renderSelection = () => renderESIMDirectory(directory, inventory, simStatus, eid.value, profiles.value);

  function pickProfile() {
    const card = cards.find(item => item.eid === eid.value);
    for (const item of profileFields) item.hidden=!card || Boolean(card.readOnly);
    commands.hidden=!card || Boolean(card.readOnly);
    const preferred = card?.profiles?.some(profile => profile.iccid === profiles.value) ? profiles.value : inventory?.iccid;
    choose(profiles, esimProfileOptions(card?.profiles || [], inventory?.iccid), preferred);
    renderSelection();
  }
  eid.addEventListener('change', pickProfile);
  profiles.addEventListener('change', renderSelection);
  async function request(path, fields = {}, timeout = 30000) {
    return (await post(path, {source:'external',device:device.id,...fields}, timeout)).json();
  }
  function renderFacts(list, values) {
    list.replaceChildren();
    for (const [label, value] of values) {
      if (!value) continue;
      const row = document.createElement('div');
      row.className = 'list-row';
      const title = document.createElement('dt'), data = document.createElement('dd');
      setText(title, label);
      setText(data, value);
      row.append(title, data);
      list.append(row);
    }
  }
  async function load() {
    const state = await request('mobile/settings');
    renderFacts(details,[
      ['SIM 状态', {READY:'就绪','SIM PIN':'等待 PIN','SIM PUK':'等待 PUK'}[state.sim] || state.sim],
      ['IMEI', state.imei || '读取中'], ['IMSI', state.imsi || '读取中'], ['ICCID', state.iccid || '读取中'], ['驻网状态', simRegistration(state)], ['运营商', state.operatorName || '读取中'], ['运营商代码', state.plmn],
      ['手机号码', state.phone],
      ['PIN 锁定',state.pinLock==='1'?'开启':state.pinLock==='0'?'关闭':''],
      ['PIN / PUK 剩余',state.pinRemaining!==undefined ? state.pinRemaining+' / '+state.pukRemaining : ''],
      ['当前网络', [state.access,state.band,state.channel].filter(Boolean).join(' · ')],
      ['信号', number(state.signalDbm,' dBm')],
    ]);
    updatePIN(state);
    wfcProxyPanel.updateE911(state);
    const result = await request('esim', {action:'list'}).finally(()=>wfcProxyPanel.setSIM(state.iccid || ''));
    simStatus = state;
    const previousEID=eid.value;
    const iccid = result.iccid || state.iccid;
    const previous = iccid && inventory?.iccid === iccid ? cards : [];
    const current = result.cards || [];
    cards = result.partial ? [...new Map([...previous,...current].map(chip=>[chip.eid,chip])).values()] : current;
    inventory = {...result, cards, iccid};
    choose(eid, esimEIDOptions(cards), previousEID || inventory.activeEid);
    pickProfile();
    settings.hidden = cards.length === 0;
    if (!current.length) {
      const reason = {
        'SIM PIN':'SIM 已锁定，请输入 PIN 后重新读取',
        'SIM PUK':'SIM 需要 PUK 解锁',
        'NOT INSERTED':'扩展设备未检测到 SIM',
      }[state.sim];
      if (reason) return {warning:reason};
      if (result.partial) return {warning:cards.length ? 'eSIM 查询未完成 · 显示本卡上次读取结果' : 'eSIM 查询未完成，请重试', retry:true};
      return {warning:state.sim === 'READY' ? 'SIM 已就绪 · 未检测到可管理的 eSIM' : '未检测到可管理的 eSIM'};
    }
    if (current.every(chip=>chip.readOnly)) return {warning:'已读取 EID · 当前 Profile 管理通道不可用'};
    if (result.partial || current.some(chip=>chip.error)) return {warning:current.length + ' 个扩展 EID · 部分资料读取未完成', retry:true};
    return current.length + ' 个扩展 EID';
  }
  async function run(callback, label, feedback=output) {
    if (busy) return false;
    busy = true;
    const buttons = [...content.querySelectorAll('button:not(.select-trigger)'), wfc];
    for (const button of buttons) button.disabled = true;
    showSaveResult(feedback, 'pending', '', label);
    try {
      const detail = await callback();
      if (typeof detail==='string') showSaveResult(feedback, 'success', detail, label);
      else if (detail?.warning) showSaveResult(feedback, 'warning', detail.warning, label);
      else if (detail?.pending) setText(feedback, detail.pending);
      return !detail?.retry;
    } catch (error) {
      showSaveResult(feedback, 'error', error, label);
      return false;
    } finally {
      for (const button of buttons) button.disabled = false;
      busy = false;
    }
  }
  refresh.addEventListener('click', () => void run(load, '读取'));
  wfc.addEventListener('click', () => void run(async () => {
    wfcDetails.hidden=true;
    const status = await request('mobile/settings', {action:'wfc-check'});
    const application={accessible:'逻辑通道可打开',listed:'目录已识别，通道未打开','not-listed':'卡上未列出'};
    renderFacts(wfcDetails,[
      ['Wi-Fi 上联',status.wifiConnected===true?'公网可用':status.wifiConnected===false?'无已验证公网':'未能确认'],
      ['本机移动数据',status.cellularConnected===true?'公网可用':status.cellularConnected===false?'无已验证公网':'未能确认'],
      ['自动接入',status.underlay==='cellular'?'本机移动数据':status.underlay==='wifi'?'上联 Wi-Fi':'暂无可用网络'],
      ['USIM',application[status.usim] || '未能确认'],
      ['ISIM',application[status.isim] || '未能确认'],
    ]);
    wfcDetails.hidden=false;
    return '';
  },'检测',wfcFeedback));
  for (const [action,label] of [['enable','启用'],['disable','停用'],['nickname','重命名'],['delete','删除'],['download','下载']]) {
    const button = actionButton(label);
    commands.append(button);
    button.addEventListener('click', async () => {
      const chip = cards.find(item => item.eid === eid.value);
      if (!chip || ((action !== 'download') && !profiles.value)) {
        showSaveResult(output,'error','请选择 EID 和 Profile',label);
        return;
      }
      const target=profiles.value;
      const needsConfirmation=['enable','disable','delete'].includes(action);
      if (needsConfirmation) {
        const entry=chip.profiles?.find(profile => profile.iccid === target);
        if (!entry || !await confirmProfileAction(action, entry, chip.eid)) return;
      }
      void run(async () => {
        if (eid.value!==chip.eid || profiles.value!==target) return {pending:'选择已变化，请重新操作'};
        if (needsConfirmation && !cards.some(card => card.eid === chip.eid && card.aid === chip.aid &&
          card.profiles?.some(profile => profile.iccid === target))) return {pending:'Profile 列表已变化，请重新操作'};
        const values={action,aid:chip.aid,eid:chip.eid};
        if (action === 'download') {
          values.activationCode=code.value;
          values.confirmationCode=confirmation.value;
        } else {
          values.iccid=target;
          if (action === 'nickname') values.nickname=name.value;
          if (action === 'delete') values.confirmed=true;
        }
        if (action === 'delete' || action === 'download') {
          const result=await writeESIMProfile({source:'external',device:device.id,...values}, 190000);
          if (result.profileResult === 'unconfirmed') return {pending:result.notice};
          updateESIMProfileReadback(cards.find(card => card.eid === chip.eid), result);
          if (eid.value === chip.eid) {
            pickProfile();
            if (result.downloadICCID && Array.from(profiles.options).some(option => option.value === result.downloadICCID)) {
              profiles.value = result.downloadICCID;
              syncPickers.get(profiles)?.();
              renderSelection();
            }
          }
          if (action === 'download') code.value = confirmation.value = '';
          return result.notice;
        }
        const result=await request('esim', values, 110000);
        if (result.switchState==='recovering') {
          return {pending:'Profile 已写入 · 模组正在重新识别 SIM，恢复后读取当前 ICCID'};
        }
        if (result.switchState==='unconfirmed') {
          return {pending:'Profile 已写入 · 基带尚未确认新的 SIM 状态，请重新读取核对'};
        }
        if (result.dataError) {
          await load().catch(() => {});
          return {pending:'Profile 已启用 · ' + result.dataError};
        }
        try {
          const message=await load();
          return result.notice || message;
        } catch {
          return result.switchState==='verified'?'基带已确认 · Profile 列表稍后重新读取':{pending:'模组已接受操作 · 暂未读到更新后的列表'};
        }
      }, label);
    });
  }
  const notificationsButton = actionButton('通知管理');
  commands.append(notificationsButton);
  notificationsButton.addEventListener('click', () => {
    if (busy || !cards.length || cards.every(chip => chip.readOnly)) return;
    const deviceTitle = [device.name, device.label, device.product, device.model]
      .find(value => typeof value === 'string' && value.trim())?.trim() || '扩展设备';
    openESIMNotificationsDialog({
      heading: 'eSIM 通知管理 · ' + deviceTitle,
      getCards: () => cards,
      call: (operation, params = {}, timeout = 45000, useReceipt = false) =>
        useReceipt
          ? writeESIMNotification({source:'external', device:device.id, action:operation, ...params}, timeout)
          : request('esim', {action:operation, ...params}, timeout),
    });
  });
  card.refreshSIM = registerRefresh(card, () => card.isConnected && !busy ? run(load, '读取') : false);
  void card.refreshSIM().catch(error => setText(output,error.message));
  return [card, wfcProxyPanel.panel, pinCard];
}

function showSIMStatus(node, label, state = 'pending') {
  if (node.dataset.state !== state) node.dataset.state = state;
  setText(node, label);
}

// Use the active SIM's home MCC. A North American phone number or the
// currently visited network alone does not identify a US subscription.
function e911Settings() {
  const carriers = [
    ['AT&T', 'https://www.att.com/support/article/wireless/KM1359697/'],
    ['T-Mobile', 'https://www.t-mobile.com/support/account/change-your-billing-and-e911-address', 'https://www.t-mobile.com/account/profile'],
    ['Verizon', 'https://www.verizon.com/support/knowledge-base-201651/'],
    ['Tello', 'https://tello.com/help_center/device-settings/what-is-the-e911-emergency-address', 'https://tello.com/account/my_settings'],
    ['US Mobile', 'https://www.usmobile.com/help/docs/troubleshooting-and-setup/setting-up-device/wifi-calling'],
    ['Mint Mobile', 'https://www.mintmobile.com/features/wifi-calling-text/', 'https://my.mintmobile.com/'],
    ['RedPocket', 'https://help.redpocket.com/what-is-an-e911-address-and-how-do-i-set-it', 'https://www.redpocket.com/my-lines'],
  ];
  const carrier = document.createElement('select');
  carrier.append(new Option('选择实际运营商', ''), ...carriers.map(([name]) => new Option(name, name)));
  const carrierLink = label => {
    const link = document.createElement('a');
    link.className = 'button';
    link.target = '_blank';
    link.rel = 'noopener noreferrer';
    link.textContent = label;
    link.hidden = true;
    return link;
  };
  const guide = carrierLink('官方指引');
  const account = carrierLink('运营商账户');
  const actions = document.createElement('div');
  actions.className = 'advanced-actions';
  actions.append(field('运营商', themedSelect(carrier, '选择实际运营商')), account, guide);
  const note = document.createElement('p');
  note.className = 'field-note';
  note.textContent = '如运营商要求 E911，请在运营商账户或手机的 Wi-Fi Calling 菜单登记实际地址，再返回核对 IMS 注册状态。';
  const section = workspaceSection('E911 紧急地址', note, actions);
  section.classList.add('zte-wfc-e911');
  section.hidden = true;
  carrier.addEventListener('change', () => {
    const [, guideURL, accountURL] = carriers.find(([name]) => name === carrier.value) || [];
    for (const [link, url] of [[guide, guideURL], [account, accountURL]]) {
      link.hidden = !url;
      if (url) link.href = url;
      else link.removeAttribute('href');
    }
  });
  let activeSIM;
  section.setIdentity = identity => {
    const us = Boolean(identity?.iccid && /^(310|311|312|313|314|315|316)\d{5,12}$/.test(identity.imsi || ''));
    if (identity?.iccid !== activeSIM) {
      activeSIM = identity?.iccid;
      carrier.value = '';
      carrier.dispatchEvent(new Event('change'));
    }
    section.hidden = !us;
  };
  return section;
}

function wifiCallingCard(toggle, connectionLabels, settings) {
  const card = block('Wi-Fi Calling', 'wifi-calling', true);
  card.classList.add('zte-wfc-card');
  const panel = card.lastElementChild;
  panel.classList.add('zte-sim-wfc');
  panel.dataset.refreshContent = 'custom';
  const status = document.createElement('output');
  status.className = 'zte-sim-status zte-read-result';
  status.setAttribute('aria-live','polite');
  const progress = document.createElement('div');
  progress.className = 'zte-wfc-stages';
  const stages = [
    ['连接进度', connectionLabels],
    ['服务验证', ['收短信','发短信','来电信令']],
  ].flatMap(([heading, labels]) => {
    const list = document.createElement('ol');
    list.className = 'zte-wfc-progress';
    list.style.setProperty('--zte-wfc-columns', labels.length);
    list.setAttribute('aria-label', heading);
    progress.append(workspaceSection(heading, list));
    return labels.map(title => {
      const marker = document.createElement('li');
      const label = document.createElement('span');
      const detail = document.createElement('small');
      label.textContent = title;
      detail.textContent = '读取中';
      marker.append(label, detail);
      list.append(marker);
      return {marker, detail};
    });
  });
  settings.classList.add('zte-wfc-settings');
  const e911 = e911Settings();
  panel.append(switchRow('启用 Wi-Fi Calling', toggle), status, settings, progress, e911);
  function update(label, readings = [], state) {
    showSIMStatus(status, label, state);
    stages.forEach(({marker, detail}, index) => {
      const [state, text] = readings[index] || ['idle', '—'];
      if (marker.dataset.state !== state) marker.dataset.state = state;
      setText(detail, text);
    });
  }
  return {card, panel, status, update, updateE911:e911.setIdentity};
}

function wfcServiceStages(sms, registered, voiceEnabled) {
  const history=sms.history || {};
  const when=at=>new Date(at).toLocaleString(undefined,{month:'numeric',day:'numeric',hour:'2-digit',minute:'2-digit'});
  const past=(at,label)=>at?['idle',label+' · '+when(at)]:['idle','尚无实测记录'];
  let rx=past(history.Received,'上次收件'), tx=past(history.Sent,({delivered:'上次送达',sent:'上次受理',failed:'上次失败',uncertain:'上次结果待确认'})[history.SendState] || '上次提交'), voice=past(history.Voice,'上次来电');
  if (registered) {
    if (sms.receivedAt) rx=['ready','已收件 · '+when(sms.receivedAt)];
    if (['spool','decode','archive'].includes(sms.smsError)) rx=['unavailable','接收或归档异常'];
    if (sms.sendState==='delivered') tx=['ready','已送达'];
    else if (['sent','sent-unfiled'].includes(sms.sendState)) tx=['waiting','已受理，待送达'];
    else if (['failed','uncertain'].includes(sms.sendState)) tx=['unavailable',sms.sendState==='failed'?'发送失败':'结果待确认'];
    if (sms.voiceAt) voice=['ready',sms.voiceState==='rejected'?'已拒接 · '+when(sms.voiceAt):'已收到来电 · '+when(sms.voiceAt)];
    else if (!voiceEnabled && !history.Voice) voice=['idle','未开启检测'];
  }
  if (sms.downlinkInterrupted) {
    rx = ['unavailable','接收连接中断，正在恢复'];
    if (voiceEnabled) voice = ['unavailable','等待来电通道恢复'];
  }
  return [rx,tx,voice];
}

function externalWFCProxyPanel(device, conditionActions, conditionDetails) {
  const start=document.createElement('input');
  start.type='checkbox';
  start.setAttribute('role','switch');
  const voiceTest=document.createElement('input');
  voiceTest.type='checkbox';
  voiceTest.setAttribute('role','switch');
  const voiceRow=switchRow('IMS 来电检测',voiceTest);
  const source = wfcUnderlaySelect('cellular');
  const transport = wfcSIPTransportSelect();
  const savedProxy=document.createElement('select');
  const name=document.createElement('input');
  name.maxLength=40;
  const address=document.createElement('input');
  address.placeholder='socks5://主机:端口 或 https://主机:端口';
  address.spellcheck=false;
  const account=document.createElement('input');
  account.autocomplete='off';
  const secret=document.createElement('input');
  secret.type='password';
  secret.autocomplete='new-password';
  const enable=document.createElement('input');
  enable.type='checkbox';
  enable.setAttribute('role','switch');
  const fields=document.createElement('div');
  fields.className='advanced-fields';
  const settings = document.createElement('div');
  settings.className = 'advanced-fields';
  settings.append(field('接入网络',themedSelect(source,'自动选择')),field('IMS 信令协议',themedSelect(transport,'TCP')),
    field('通话专用代理',themedSelect(savedProxy,'新建代理')),switchRow('使用代理',enable));
  fields.append(field('代理名称',name),field('代理地址',address),field('账号',account),field('密码',secret));
  const {card, panel, update, updateE911} = wifiCallingCard(start,['接入网络','SIM 鉴权','IPsec 隧道','IMS 注册'],settings);
  const buttons=document.createElement('div');
  buttons.className='advanced-actions';
  const apply=actionButton('保存设置'), save=actionButton('保存代理'), remove=actionButton('删除代理'), test=actionButton('检测通路');
  buttons.append(apply,save,remove,test);
  const feedback=document.createElement('output');
  feedback.className='zte-save-feedback';
  feedback.setAttribute('aria-live','polite');
  const diagnostics = workspaceSection('Wi-Fi Calling 独立通路', voiceRow);
  diagnostics.className = 'zte-wfc-diagnostics';
  tip(diagnostics,'来电检测会重新注册 IMS，用于确认振铃和拒接。双向音频尚未接入。');
  diagnostics.append(fields,buttons,feedback,conditionActions,conditionDetails);
  panel.append(diagnostics);
  let iccid='', profiles={}, busy=false, timer, enabled=false;

  function renderLive(result) {
    if (!result) return;
    if (typeof result.enabled==='boolean') enabled=result.enabled;
    start.checked=enabled;
    if (typeof result.voiceTest==='boolean') voiceTest.checked=result.voiceTest;
    const link=wfcUnderlayLabels[result.underlay];
    const registered=result.registered===true;
    const tunnel=result.tunnel===true;
    const auth=tunnel;
    const want=enabled ? ['waiting','等待'] : ['idle','—'];
    const values=[link?['ready',link]:want,auth?['ready','已通过']:result.stage==='epdg_eap_aka'?['waiting','正在鉴权']:want,
      tunnel?['ready','已建立']:result.stage==='epdg_ipsec'?['waiting','正在协商']:want,
      registered?['ready','已注册']:tunnel?['waiting','正在注册']:want,
      ...wfcServiceStages(result,registered,result.voiceTest)];
    const failed={sim_setup:1,epdg_eap_aka:1,epdg_ike_init:2,epdg_ipsec:2,ims_transport:3,ims_register_challenge:3,ims_aka:3,ims_register_final:3}[result.stage];
    if (enabled && result.state==='retrying' && failed!==undefined) values[failed]=['unavailable','等待重试'];
    const states={off:'Wi-Fi Calling 已关闭',starting:'等待线路启动',connecting:'正在连接',ready:'IMS 已注册，短信状态见下方',
      'waiting-network':'等待所选接入网络','waiting-sim':'等待活动 SIM','proxy-unavailable':'请选择已保存的代理',
      retrying:'本次注册未完成，将自动重试',unavailable:'启动暂不可用',checking:'等待状态更新'};
    const retry=result.retryAt>Date.now()?'下次尝试 '+new Date(result.retryAt).toLocaleTimeString():'';
    const tone = result.downlinkInterrupted || result.failure || result.state === 'retrying' ? 'warning' :
      result.state === 'off' ? 'neutral' : result.state === 'unavailable' ? 'error' : registered ? 'success' : 'pending';
    update([(result.downlinkInterrupted ? 'IMS 接收连接中断，正在恢复' : states[result.state]) || '正在读取',result.failure,retry].filter(Boolean).join(' · '), values, tone);
  }

  async function poll() {
    const current=iccid;
    if (!current || !card.open || !canPoll(panel, poll)) return;
    try {
      if (!busy && !panel.closest('[hidden]')) {
        const live=await request('status');
        if (current===iccid && !busy) renderLive(live);
      }
    } catch {} finally {
      if (current===iccid && card.open && canPoll(panel, poll)) timer=setTimeout(poll,3000);
    }
  }

  function showProxy() {
    const current=Object.hasOwn(profiles,savedProxy.value) ? profiles[savedProxy.value] : undefined;
    name.value=savedProxy.value;
    address.value=current?.url || '';
    account.value=current?.username || '';
    secret.value='';
    secret.placeholder=current?.passwordSet?'已保存，留空沿用':'';
    remove.disabled=busy || !current;
  }
  function show(data, selection=data.proxyName) {
    profiles=data.profiles || {};
    syncOptions(savedProxy,[new Option('新建代理',''),...Object.keys(profiles).sort().map(key=>new Option(key,key))]);
    savedProxy.value=Object.hasOwn(profiles,selection) ? selection : '';
    source.value=data.underlay || 'auto';
    transport.value=data.sipTransport || 'tcp';
    enable.checked=Boolean(data.proxyEnabled);
    syncPickers.get(savedProxy)?.();
    syncPickers.get(source)?.();
    syncPickers.get(transport)?.();
    showProxy();
    renderLive(data.live);
  }
  function setBusy(value) {
    busy=value;
    for (const control of [start,voiceTest,apply,save,test,source,transport,savedProxy,name,address,account,secret,enable]) control.disabled=value || !iccid;
    remove.disabled=value || !iccid || !savedProxy.value;
    syncPickers.get(savedProxy)?.();
    syncPickers.get(source)?.();
    syncPickers.get(transport)?.();
  }
  async function request(action, data={}) {
    return (await post('mobile/wfc-transport',{source:'external',device:device.id,iccid,action,...data},40000)).json();
  }
  async function run(action, data, label, readback) {
    if (busy || !iccid) return;
    const current=iccid;
    setBusy(true);
    showSaveResult(feedback,'pending','',label);
    try {
      const result=await request(action,data);
      if (current!==iccid || !panel.isConnected) return;
      const status=readback(result);
      showSaveResult(feedback,status?.state || 'success',status?.detail || '',label);
    } catch (error) {
      if (current===iccid) showSaveResult(feedback,'error',error,label);
      start.checked=enabled;
    } finally {
      setBusy(false);
      if (current!==iccid && iccid) load();
    }
  }
  const load=()=>void run('list',{},'读取',result=>show(result));
  start.addEventListener('change',()=>void run('enable',{enabled:start.checked},start.checked?'开启':'关闭',result=>renderLive(result.live)));
  voiceTest.addEventListener('change',()=>void run('voice-test',{enabled:voiceTest.checked},'保存',result=>renderLive(result.live)));
  savedProxy.addEventListener('change',showProxy);
  save.addEventListener('click',()=>{
    const key=name.value.trim();
    void run('save',{name:key,url:address.value,username:account.value,proxyPassword:secret.value,
      keepPassword:key===savedProxy.value},'保存代理',result=>show(result,key));
  });
  remove.addEventListener('click',()=>void run('remove',{name:savedProxy.value},'删除代理',result=>show(result)));
  apply.addEventListener('click',()=>void run('settings',{name:savedProxy.value,underlay:source.value,sipTransport:transport.value,proxyEnabled:enable.checked},'保存设置',result=>show(result)));
  test.addEventListener('click',()=>void run('test',{},'检测',result=>{
    const link=result.underlay==='cellular'?'本机移动数据':'上联 Wi-Fi';
    const ports=(result.ports || []).map(item=>'UDP '+item.port+' '+({response:'收到 IKE 响应','ike-notify':'收到 IKE 通知 '+item.notify,
      timeout:'未收到响应','not-sent':item.error || '请求未发出','proxy-error':item.error || '代理连接失败'}[item.state] || '未确认'));
    const reached=result.ports?.some(item=>item.state==='response' || item.state==='ike-notify');
    return {state:reached?'success':'error',detail:[link,result.transport || '直连',...ports].join(' · ')};
  }));
  setBusy(false);
  update('等待活动 SIM 或 Profile 就绪');
  card.addEventListener('toggle', () => {
    clearTimeout(timer);
    if (card.open) void poll();
  });
  return {panel:card,updateE911,setSIM(value){
    if (value===iccid) return;
    iccid=value;
    clearTimeout(timer);
    conditionDetails.hidden=true;
    renderLive({enabled:false,state:value?'checking':'waiting-sim',voiceTest:false});
    show({});
    if (!busy) setBusy(false);
    setText(feedback,'');
    if (value) {load();timer=setTimeout(poll,1500);}
  }};
}

function mountZTEMobileSettings(page) {
  const request = async (action, fields) => (await post('mobile/settings', {action, ...fields}, ['apply-bands','auto-operator'].includes(action) ? 60000 : undefined)).json();
  const profiles = zteSettingsCard(page, 'sim-profiles', 'SIM 管理', true);
  if (profiles) {
    profiles.classList.add('zte-sim-layout');
    const first = profiles.closest('#zte-sim-profiles');
    if (first) first.parentElement.prepend(first);
    const overview = document.createElement('div');
    overview.className = 'zte-sim-overview';
    const overviewLine = document.createElement('div');
    overviewLine.className = 'zte-sim-overview-line';
    const summary = document.createElement('p');
    summary.className = 'zte-sim-status zte-read-result';
    const counts = document.createElement('div');
    counts.className = 'zte-sim-counts';
    counts.hidden = true;
    const eidCount = document.createElement('span');
    const profileCount = document.createElement('span');
    counts.append(eidCount, profileCount);
    const inventoryNotice = document.createElement('output');
    inventoryNotice.className = 'zte-sim-status zte-read-result';
    inventoryNotice.setAttribute('aria-live', 'polite');
    overviewLine.append(summary, counts);
    overview.append(overviewLine, inventoryNotice);
    tip(overview, '新 SIM 或 Profile 默认关闭移动数据，已设置的开关按卡保存。');
    const slot = document.createElement('select');
    slot.append(new Option('卡槽 1','0'),new Option('卡槽 2','1'));
    const eid = document.createElement('select');
    const list = document.createElement('select');
    const eidField = field('eSIM 芯片', themedSelect(eid, '选择 EID', true));
    const profileField = field('Profile', themedSelect(list, '选择 Profile', true));
    const name = document.createElement('input');
    name.maxLength = 64;
    const activation = document.createElement('input');
    activation.type = 'password';
    activation.placeholder = 'LPA:1$…';
    activation.maxLength = 1024;
    activation.autocomplete = 'off';
    const confirmation = document.createElement('input');
    confirmation.type = 'password';
    confirmation.maxLength = 32;
    confirmation.autocomplete = 'off';
    const fields = document.createElement('div');
    fields.className = 'advanced-fields';
    fields.append(field('卡槽', themedSelect(slot, '选择卡槽')), eidField, profileField,
      field('Profile 名称',name), field('运营商激活码',activation), field('确认码（可选）',confirmation));
    const wfc = document.createElement('input');
    wfc.type = 'checkbox';
    wfc.setAttribute('role', 'switch');
    wfc.disabled = true;
    const airplane = document.createElement('input');
    airplane.type = 'checkbox';
    airplane.setAttribute('role', 'switch');
    airplane.disabled = true;
    const wfcEvidence = document.createElement('p');
    wfcEvidence.className = 'field-note';
    wfcEvidence.hidden = true;
    const registrationActions = document.createElement('div');
    registrationActions.className = 'advanced-actions';
    const profileControls = document.createElement('div');
    profileControls.className = 'zte-sim-profile-controls';
    profileControls.append(fields);
    const {action,status,available} = zteSettingActions(profileControls);
    status.className = 'zte-sim-operation';
    const activeProxy=document.createElement('select');
    const wfcUnderlay = wfcUnderlaySelect('external');
    const sipTransport = wfcSIPTransportSelect();
    wfcUnderlay.disabled = sipTransport.disabled = true;
    const wfcSettings = document.createElement('div');
    wfcSettings.className = 'advanced-fields';
    wfcSettings.append(field('接入网络',themedSelect(wfcUnderlay,'自动选择')),
      field('IMS 信令协议',themedSelect(sipTransport,'TCP')), field('通话专用代理',themedSelect(activeProxy,'直连')));
    const {card:wifiCallingCardElement, panel:wifiCalling, status:wfcStatus, update:updateWfcProgress, updateE911} =
      wifiCallingCard(wfc, ['接入网络','SIM 鉴权','IPsec 隧道','IMS 注册'], wfcSettings);
    wifiCalling.append(wfcEvidence);
    const airplaneRow = switchRow('飞行模式', airplane);
    airplaneRow.classList.add('zte-sim-airplane');
    const airplaneNote = document.createElement('p');
    airplaneNote.id = 'zte-sim-airplane-note';
    airplaneNote.textContent = '飞行模式独立设置，开启后可手动打开 Wi-Fi。';
    airplaneRow.append(airplaneNote);
    airplane.setAttribute('aria-describedby', airplaneNote.id);
    const directory=document.createElement('div');
    profiles.append(overview, profileControls, directory, airplaneRow);
    profiles.parentElement.after(wifiCallingCardElement);
    let inventory;
    let reading = false;
    let editing = false;
    let requestID = 0;
    const esim = async (operation, targetSlot, values = {}) =>
      (await post('esim', {action:operation, slot:targetSlot, ...values}, operation === 'list' ? 19000 : 445000)).json();
    const simMissing = data => ['ABSENT','NOT_READY','CARD_IO_ERROR'].includes(data?.simState);
    const currentCard = () => inventory?.cards?.find(card => card.eid === eid.value);
    const currentProfile = () => currentCard()?.profiles?.find(entry => entry.iccid === list.value);
    const aidKey = () => 'zte-selected-aid:' + slot.value;
    let preferredProfile='';
    const selectRows = () => {
      const rows = currentCard()?.profiles || [];
      syncOptions(list, esimProfileOptions(rows, inventory?.iccid));
      const selected = rows.find(row=>row.iccid===preferredProfile) || rows.find(row => row.iccid === inventory?.iccid) || rows.find(row => row.state === 'enabled') || rows[0];
      if (selected) list.value = selected.iccid;
      syncPickers.get(list)?.();
      updateActions();
    };
    const showInventory = data => {
      inventory = data;
      const cards = data?.cards || [];
      counts.hidden = !cards.length;
      if (cards.length) {
        setText(eidCount, cards.length + ' 个 EID');
        setText(profileCount, cards.reduce((total, card) => total + (card.profiles?.length || 0), 0) + ' 个 Profile');
      }
      const message = !data ? '' : data.simLocked ? '已识别 SIM，请输入 SIM PIN 解锁' :
        !cards.length ? (simMissing(data) ? '基带暂未识别 SIM' : data.partial ? 'eSIM 查询未完成' : '已完成卡槽扫描，未识别 eSIM') :
        cards.some(card => card.error) ? '部分读取未完成' : '';
      showSIMStatus(inventoryNotice, message, data?.simLocked || simMissing(data) || data?.partial || cards.some(card => card.error) ? 'warning' : 'neutral');
      syncOptions(eid, esimEIDOptions(cards));
      let remembered;
      try { remembered = localStorage.getItem(aidKey()); } catch {}
      const selected = cards.find(card => card.aid === remembered)?.eid || data?.activeEid || cards[0]?.eid;
      if (selected) eid.value = selected;
      eidField.hidden = !cards.length;
      profileField.hidden = !cards.length;
      syncPickers.get(eid)?.();
      selectRows();
    };
    const load = async () => {
      const requestedSlot = Number(slot.value);
      const id = ++requestID;
      reading = true;
      updateActions();
      showSIMStatus(inventoryNotice, '正在读取卡片和 Profile');
      try {
        let data;
        try {
          data = await esim('list', requestedSlot);
        } catch (error) {
          if (!error.message.includes('基带忙') || id !== requestID) throw error;
          await new Promise(resolve => setTimeout(resolve, 500));
          if (id !== requestID) return;
          data = await esim('list', requestedSlot);
        }
        if (id !== requestID || !profiles.isConnected) return false;
        if (refreshBlocked(profiles)) {
          deferRefresh(profiles);
          return false;
        }
        const previous = zteProfileInventory.get(requestedSlot);
        for (const card of data.cards || []) {
          if (!card.profiles && card.error) {
            const cached = previous?.cards?.find(item => item.eid === card.eid);
            if (cached?.profiles) card.profiles = cached.profiles;
          }
        }
        zteProfileInventory.set(requestedSlot, data);
        showInventory(data);
        if (data.partial || data.cards?.some(card => card.error)) {
          retryInventory();
          return false;
        }
        inventoryRetries = 0;
        return true;
      } catch (error) {
        if (id === requestID && profiles.isConnected) {
          if (error.message.includes('基带忙')) {
            showSIMStatus(inventoryNotice, '正在等待 SIM 响应');
            retryInventory();
          } else showSIMStatus(inventoryNotice, error.message, 'error');
        }
        return false;
      } finally {
        if (id === requestID) { reading = false; updateActions(); }
      }
    };
    const refresh = registerRefresh(profiles, () => editing ? false : load());
    let inventoryTimer, inventoryRetries = 0;
    const retryInventory = () => {
      if (inventoryRetries < 3) queueInventory(1500 * ++inventoryRetries, false);
    };
    const queueInventory = (delay = 550, invalidate = true) => {
      if (invalidate) inventoryRetries = 0;
      clearTimeout(inventoryTimer);
      const readInventory = () => {
        if (!profiles.isConnected || !canPoll(page, readInventory)) return;
        if (editing || reading) return queueInventory(delay, false);
        if (refreshBlocked(profiles)) deferRefresh(profiles);
        else void refresh();
      };
      inventoryTimer = setTimeout(readInventory, delay);
    };
    const refreshButton = action('刷新列表', () => {
      inventoryRetries = 0;
      return refresh();
    });
    const recover = action('恢复识别', async () => {
      editing = slot.disabled = true;
      syncPickers.get(slot)?.();
      updateActions();
      try {
        const result = await esim('recover', Number(slot.value));
        void refreshWfc();
        return result.notice || (result.simLocked ? '已识别 SIM，请输入 SIM PIN 解锁' : 'SIM 已恢复识别');
      } finally {
        editing = slot.disabled = false;
        syncPickers.get(slot)?.();
        updateActions();
        queueInventory();
      }
    });
    const edit = async (operation, values, message) => {
      const card = currentCard();
      if (!card || card.error || editing || reading || savingRadio) return '';
      editing = slot.disabled = true;
      syncPickers.get(slot)?.();
      updateActions();
      try {
        if (operation === 'enable' || operation === 'disable') setText(status, '正在切换 Profile，等待 SIM 和管理通道就绪');
        const targetSlot=Number(slot.value), fields={eid:card.eid,aid:card.aid,...values};
        if (operation === 'download' || operation === 'delete') {
          const result=await writeESIMProfile({action:operation,slot:targetSlot,...fields}, 225000);
          if (result.profileResult === 'unconfirmed') return {pending:result.notice};
          updateESIMProfileReadback(card, result);
          if (operation === 'download') {
            activation.value = confirmation.value = '';
            if (result.downloadICCID && eid.value === card.eid) preferredProfile = result.downloadICCID;
          }
          selectRows();
          return result.notice || message;
        }
        const result = await esim(operation, targetSlot, fields);
        if (operation === 'enable' || operation === 'disable') {
          preferredProfile='';
          inventory = {...inventory, iccid:result.iccid, imsi:undefined, registration:undefined, registrationError:undefined, wwanRegistered:undefined, activeEid:result.active ? card.eid : '',
            phoneNumber:result.iccid === inventory?.iccid ? inventory.phoneNumber : undefined};
          selectRows();
          void refreshWfc();
          setSampling(0);
        }
        if (result.notice) return result.notice;
        return result.simLocked ? '已识别 SIM，请输入 SIM PIN 解锁' : message;
      } finally {
        editing = slot.disabled = false;
        syncPickers.get(slot)?.();
        updateActions();
        queueInventory();
      }
    };
    const add = action('下载配置', () => edit('download', {
      activationCode:activation.value, confirmationCode:confirmation.value,
    }, '已下载 Profile'), '下载');
    const update = (operation, label) => action(label, async () => {
      const target=list.value, targetEID=eid.value, targetSlot=slot.value, targetAID=currentCard()?.aid;
      const needsConfirmation=['enable','disable','delete'].includes(operation);
      if (needsConfirmation) {
        const entry=currentProfile();
        if (!entry || !await confirmProfileAction(operation, entry, targetEID)) return '';
      }
      if (list.value!==target || eid.value!==targetEID || slot.value!==targetSlot || currentCard()?.aid!==targetAID ||
          (needsConfirmation && !currentProfile())) {
        return '选择已变化，请重新操作';
      }
      const message = await edit(operation, {iccid:target, nickname:name.value, confirmed:operation === 'delete'},
        operation === 'nickname' ? '名称已更新' : label + '成功');
      if (message && (operation === 'enable' || operation === 'disable')) void refreshWfc();
      return message;
    }, operation === 'nickname' || (operation === 'delete' && '删除'));
    const enable = update('enable','切换配置');
    const disable = update('disable','停用配置');
    const rename = update('nickname','保存名称');
    const remove = update('delete','移除配置');
    const notificationsButton = action('通知管理', () => {
      if (!inventory?.cards?.length || editing || reading || savingRadio) return '';
      const targetSlot = Number(slot.value);
      openESIMNotificationsDialog({
        heading: 'eSIM 通知管理 · 卡槽 ' + (targetSlot + 1),
        getCards: () => inventory?.cards || [],
        call: (operation, params = {}, timeout = 45000, useReceipt = false) =>
          useReceipt
            ? writeESIMNotification({action:operation, slot:targetSlot, ...params}, timeout)
            : post('esim', {action:operation, slot:targetSlot, ...params}, timeout).then(res => res.json()),
      });
      return '';
    });
    function updateActions() {
      const card = currentCard();
      const entry = currentProfile();
      const canEdit = !!card && !card.error && !editing && !reading && !savingRadio;
      available(refreshButton, !editing && !reading);
      recover.hidden = !simMissing(inventory);
      available(recover, !editing && !reading && !savingRadio);
      available(add, canEdit);
      available(enable, canEdit && !!entry && entry.state !== 'enabled');
      available(disable, canEdit && !!entry && entry.state === 'enabled');
      available(rename, canEdit && !!entry);
      available(remove, canEdit && !!entry && entry.state !== 'enabled');
      available(notificationsButton, Boolean(inventory?.cards?.length) && !editing && !reading && !savingRadio);
      renderESIMDirectory(directory, inventory, null, eid.value, list.value);
      page.zteSIMInventory = inventory;
      updateE911(inventory);
      if (panel?.dataset.mode === 'mobile' && page.contains(panel)) renderCellularRows();
    }

    let wfcState;
    let lastSubscription;
    let savingRadio = false;
    profiles.dataset.wfcSlot = slot.value;
    const showWFCHistory = history => {
      const registration = history?.registration;
      const tunnel = history?.tunnel;
      const details = [];
      if (tunnel) details.push('历史 ePDG 验证 ' + new Date(tunnel.checkedAt).toLocaleString() +
        (tunnel.tunnelEstablished ? ' 已通过' : ' 未通过'));
      if (registration) details.push('历史 IMS 验证 ' + new Date(registration.checkedAt).toLocaleString() +
        (registration.imsBinding ? ' 注册通过' : ' 未通过'));
      setText(wfcEvidence, details.join(' · '));
      wfcEvidence.hidden = !details.length;
    };
    profiles.markWiFiCallingStale = () => {
      if (!savingRadio) updateWfcProgress('实时状态读取中，正在重试');
    };
    const showWfc = data => {
      if (data.slot !== Number(slot.value)) return;
      if (!editing && lastSubscription !== undefined && lastSubscription !== data.subscription &&
          (lastSubscription || data.subscription)) {
        if (!data.active && inventory) {
          inventory = {...inventory, iccid:undefined, activeEid:'', phoneNumber:undefined, imsi:undefined,
            registration:undefined, registrationError:undefined, wwanRegistered:undefined};
          selectRows();
        }
        queueInventory();
        void refreshSummary();
      }
      lastSubscription = data.subscription || '';
      wfcState = data;
      wfc.checked = data.enabled === true;
      wfc.disabled = !data.active || savingRadio;
      if (!editorActive(wfcSettings)) {
        syncOptions(activeProxy,[new Option('直连',''),...(data.proxyNames||[]).map(n=>new Option(n,n))]);
        activeProxy.value = data.proxyName || '';
        activeProxy.disabled = !data.active || savingRadio;
        syncPickers.get(activeProxy)?.();
        wfcUnderlay.value = data.underlay || 'auto';
        sipTransport.value = data.sipTransport || 'tcp';
        wfcUnderlay.disabled = sipTransport.disabled = !data.active || savingRadio;
        syncPickers.get(wfcUnderlay)?.();
        syncPickers.get(sipTransport)?.();
      }
      airplane.checked = data.airplane === true;
      airplane.disabled = typeof data.airplane !== 'boolean' || savingRadio;
      showWFCHistory(data.independentVerification);
      if (!data.active || !data.enabled) {
        const waiting = data.state === 'switching' || !data.active;
        updateWfcProgress(data.state === 'switching' ? '正在切换 Profile' :
          waiting ? '等待活动 SIM 或 Profile 就绪' : 'Wi-Fi Calling 已关闭', [], waiting ? 'pending' : 'neutral');
        return;
      }
      const {available, source, connected, sms, registered, nativeIMS, tunnel, received} = wfcSignals(data);
      const linkName = wfcUnderlayLabels[source];
      const preference = data.underlay || 'auto';
      const wait = ['idle', '等待接入网络'];
      const voice = nativeIMS && data.wifiVoiceAvailable === true;
      const label = available === false ? (preference === 'auto' ? '等待可用接入网络' : wfcUnderlayLabels[preference] + '暂不可用') :
        !connected ? '正在确认接入网络' :
        sms.downlinkInterrupted ? 'IMS 接收连接中断，正在恢复' : registered ? 'IMS 已注册 · ' + (received ? '本次已收到 IMS 短信' : '等待实际收件') :
        nativeIMS ? '系统 IMS 已注册 · 等待服务验证' :
        sms.state === 'unavailable' ? '独立短信服务暂不可用' : sms.state === 'connecting' ?
          (tunnel ? 'ePDG 已建立 · 正在注册 IMS' : '正在建立 ePDG 通道') :
          sms.state === 'checking' ? '实时状态读取中' : '等待 Wi-Fi Calling 会话';
      updateWfcProgress(label, [
        connected && linkName ? ['ready', linkName] : available === false ? ['unavailable', '未连接'] : ['idle', '待确认'],
        tunnel ? ['ready', '已通过'] : sms.stage === 'epdg_eap_aka' ? ['waiting', '正在鉴权'] : wait,
        tunnel ? ['ready', '已建立'] : connected ? ['waiting', '未建立'] : wait,
        registered || nativeIMS ? ['ready', '已注册'] : connected ? ['waiting', '未注册'] : wait,

        ...wfcServiceStages(sms,registered,voice || registered),
      ], available === false || sms.downlinkInterrupted || sms.state === 'unavailable' ? 'warning' :
        registered || nativeIMS ? 'success' : 'pending');
    };
    profiles.applyWiFiCalling = data => { if (!savingRadio) showWfc(data); };
    const refreshWfc = registerRefresh(wfcStatus, async () => {
      const requestedSlot = slot.value;
      try {
        const data = await (await post('mobile/wfc', {slot:requestedSlot})).json();
        if (profiles.isConnected && !savingRadio) showWfc(data);
      } catch {
        if (profiles.isConnected && requestedSlot === slot.value) profiles.markWiFiCallingStale();
      }
    });
    void refreshWfc();
    mountWFCTransport(wifiCalling, slot, registrationActions, (requestedSlot, result) => {
      if (wfcState && requestedSlot === slot.value && result.subscription === wfcState.subscription &&
          result.independentVerification) {
        showWFCHistory(result.independentVerification);
      }
    });
    const saveRadio = async (kind, enabled) => {
      if (!wfcState || savingRadio || editing) return;
      savingRadio = wfc.disabled = airplane.disabled = slot.disabled = true;
      for (const select of [activeProxy,wfcUnderlay,sipTransport]) {
        select.disabled = true;
        syncPickers.get(select)?.();
      }
      syncPickers.get(slot)?.();
      updateActions();
      try {
        if (kind === 'wfc') {
          wfcState = await (await post('mobile/wfc', {slot:slot.value, enabled, subscription:wfcState.subscription})).json();
        } else if (['proxyName','underlay','sipTransport'].includes(kind)) {
          wfcState = await (await post('mobile/wfc', {slot:slot.value, [kind]:enabled, subscription:wfcState.subscription})).json();
        } else {
          const data = await (await post('stock/set', {cmd:168, airplane_state:enabled ? '1' : '0'})).json();
          wfcState = {...wfcState, airplane:String(data.airplane_state) === '1', wifiConnected:undefined, wifiSMS:undefined};
        }
        setTimeout(() => { if (profiles.isConnected) void refreshWfc(); }, 1800);
      } catch (error) {
        savingRadio = false;
        showWfc(wfcState);
        showSIMStatus(wfcStatus, error.message, 'error');
        return;
      } finally {
        savingRadio = slot.disabled = false;
        syncPickers.get(slot)?.();
        wfc.disabled = !wfcState.active;
        airplane.disabled = typeof wfcState.airplane !== 'boolean';
        updateActions();
      }
      showWfc(wfcState);
    };
    wfc.addEventListener('change', () => void saveRadio('wfc', wfc.checked));
    activeProxy.addEventListener('change',()=>void saveRadio('proxyName',activeProxy.value));
    wfcUnderlay.addEventListener('change',()=>void saveRadio('underlay',wfcUnderlay.value));
    sipTransport.addEventListener('change',()=>void saveRadio('sipTransport',sipTransport.value));
    airplane.addEventListener('change', () => void saveRadio('airplane', airplane.checked));
    slot.addEventListener('change', () => {
      ++requestID;
      inventoryRetries = 0;
      clearTimeout(inventoryTimer);
      const selectedSlot = Number(slot.value);
      setText(status, '');
      showInventory(zteProfileInventory.get(selectedSlot));
      void load();
      wfcState = undefined;
      wfc.disabled = airplane.disabled = true;
      wfc.checked = false;
      for (const [select, value] of [[wfcUnderlay,'auto'],[sipTransport,'tcp'],[activeProxy,'']]) {
        select.value = value;
        select.disabled = true;
        syncPickers.get(select)?.();
      }
      profiles.dataset.wfcSlot = String(selectedSlot);
      updateWfcProgress('正在读取 Wi-Fi Calling 状态');
      wfcEvidence.hidden = true;
      setSampling();
      void refreshWfc().then(() => {
        if (profiles.isConnected && !wfcState && selectedSlot === Number(slot.value)) return refreshWfc();
      });
    });
    eid.addEventListener('change', () => {
      const aid = currentCard()?.aid;
      if (aid) {
        try { localStorage.setItem(aidKey(), aid); } catch {}
      }
      selectRows();
    });
    list.addEventListener('change', () => {preferredProfile=list.value; updateActions();});
    showInventory(zteProfileInventory.get(Number(slot.value)));
    void refresh();
    const refreshSummary = readCard(summary, 'mobile/settings', data => {
      showSIMStatus(summary, data.switching ? '正在切换 Profile' : data.active
        ? '活动 SIM 已就绪 · 移动数据' + (data.enabled ? '开启' : '关闭') : '暂未读取到活动 SIM',
        data.switching ? 'pending' : data.active ? 'success' : 'neutral');
    }, summary, {action:'sim-data'});
  }
  const bands = zteSettingsCard(page, 'bands', '频段选择', true);
  if (bands) {
    const chooser = document.createElement('div');
    chooser.className = 'zte-band-groups';
    bands.append(chooser);
    const {action,status,available} = zteSettingActions(bands);
    status.textContent = '正在读取设备支持的频段';
    const apply = action('立即应用', async () => {
      await request('apply-bands');
      return '蜂窝协议栈已恢复';
    }, true);
    const groups = [['lte','4G LTE','B'],['nr','5G NR','n']].map(([key,title,prefix]) => {
      const group = document.createElement('fieldset');
      const heading = document.createElement('legend');
      const row = document.createElement('div');
      row.className = 'zte-band-choices';
      const save = actionButton(key === 'lte' ? '保存 4G' : '保存 5G');
      const controls = document.createElement('div');
      controls.className = 'advanced-actions';
      const feedback = document.createElement('output');
      controls.append(save, feedback);
      const empty = document.createElement('p');
      empty.className = 'hint';
      empty.textContent = '正在读取可选频段。';
      group.append(heading, row, controls, empty);
      chooser.append(group);
      let supported = [], selected = new Set(), saved = '';
      const selection = () => supported.filter(band => selected.has(band));
      const reflect = (button, band) => {
        const checked = selected.has(band);
        button.setAttribute('aria-pressed', String(checked));
        button.classList.toggle('primary', checked);
        button.classList.toggle('quiet', !checked);
      };
      save.addEventListener('click', async event => {
        event.stopPropagation();
        const chosen = selection();
        if (!chosen.length) {
          showSaveResult(feedback, 'error', '请至少选择一个频段');
          return;
        }
        group.disabled = true;
        showSaveResult(feedback, 'pending');
        try {
          await request('save-bands', {rat:key,bands:chosen});
          saved = chosen.join(',');
          showSaveResult(feedback, 'success', title + ' 频段已通过回读');
        } catch (error) { showSaveResult(feedback, 'error', error); }
        finally { group.disabled = false; }
      });
      return state => {
        if (group.disabled) return;
        const edited = selection().join(',') !== saved;
        supported = (state[key] || []).map(String).sort((a,b) => Number(a) - Number(b));
        const locked = new Set((state[key + 'Locked'] || []).map(String));
        const active = supported.filter(band => locked.has(band));
        const configured = active.length ? active : supported;
        if (!edited) selected = new Set(configured);
        saved = configured.join(',');
        setText(heading, title + (supported.length ? ' · ' + supported.length + ' 个' : ''));
        syncList(row, supported, band => band, band => {
          const button = actionButton(prefix + band);
          button.addEventListener('click', event => {
            event.stopPropagation();
            if (selected.has(band)) selected.delete(band);
            else selected.add(band);
            reflect(button, band);
          });
          return button;
        }, reflect);
        save.disabled = !supported.length;
        empty.hidden = !!supported.length;
      };
    });
    const load = action('读取频段', () => readBands());
    const readBands = registerRefresh(bands, async () => {
      try {
        const state = await request('bands');
        if (!bands.isConnected) return '';
        groups.forEach(render => render(state));
        const usable = !!(state.lte?.length || state.nr?.length);
        available(apply, usable);
        load.hidden = usable;
        const message = usable ? '' : '正在读取可选频段';
        setText(status, message);
        return message;
      } catch (error) {
        setText(status, error.message);
        return error.message;
      }
    });
    available(load, true);
    void readBands();
    tip(bands, '频段来自本机固件报告。立即应用会短暂中断蜂窝网络。');
  }
  const cells = zteSettingsCard(page, 'channel', '小区锁定');
  if (cells) {
    const {render, status} = cellLockControls(cells, values =>
      post('stock/set', {cmd:175, ...values}).then(response => response.json()));
    readCard(cells, 'mobile/settings', state => render(state), status, {action:'cells'});
  }
  const pin = zteSettingsCard(page, 'pin', 'SIM PIN');
  if (pin) {
    const {render, status} = simPINControls(pin, request);
    readCard(pin, 'mobile/settings', state => render(state), status, {action:'pin'});
  }
  const operator = zteSettingsCard(page, 'operator', '运营商选择', true);
  if (operator) {
    const networks = document.createElement('select');
    const {current, action, status} = operatorControls(operator, networks);
    current.dataset.zteOperator = '';
    let options = new Map();
    const render = state => {
      options = new Map((state.operators || []).map(item => [[item.plmn,item.rat].join(':'), item]));
      syncOptions(networks, Array.from(options, ([key,item]) =>
        new Option([item.name,item.plmn].filter(Boolean).join(' · '), key)));
      syncPickers.get(networks)?.();
      select.disabled = options.size === 0;
      return [state.mode === 'auto_select' ? '自动选择' : state.mode === 'manual_select' ? '手动选择' : '',
        state.scanning ? '正在扫描' : options.size ? '找到 ' + options.size + ' 个选项' : '暂无扫描结果'].filter(Boolean).join(' · ');
    };
    const scan = action('扫描网络', async () => {
      let state = await request('scan');
      for (let attempt = 0; operator.isConnected && state.scanning && attempt < 35; attempt++) {
        status.textContent = render(state);
        await new Promise(resolve => setTimeout(resolve,1500));
        state = await request('operator');
      }
      return render(state);
    });
    const select = action('选择网络', async () => {
      const item = options.get(networks.value);
      if (!item || !await confirmAction('切换运营商可能短暂中断移动网络，继续？')) return;
      let state = await request('select-operator',{plmn:item.plmn,rat:item.rat});
      for (let attempt = 0; operator.isConnected && !['manual_success','manual_fail'].includes(state.selection) && attempt < 50; attempt++) {
        status.textContent = '正在等待运营商注册';
        await new Promise(resolve => setTimeout(resolve,1500));
        state = await request('operator');
      }
      if (state.selection === 'manual_fail') throw new Error('手动注册失败 · '+(state.registrationError || state.selection));
      return state.selection === 'manual_success' ? '已注册 · ' + render(state) : '设备仍在等待注册';
    });
    const automatic = action('自动选网',async () => {
      const state = await request('auto-operator');
      return state.mode === 'auto_select' ? render(state) : '已提交自动选网，等待设备回读';
    });
    const diagnose = action('驻网诊断', async () => registrationDiagnosis(await request('registration-diagnosis')), '诊断');
    diagnose.disabled = false;
    readCard(operator, 'mobile/settings', state => {
      setText(status, render(state)); scan.disabled = automatic.disabled = false;
    }, status, {action:'operator'});
  }
}

function mountZTEPhysicalKeys(page) {
  const content = zteSettingsCard(page, 'physical-keys', '物理按键');
  if (!content) return;
  page.querySelector('#zte-device-settings-controls')?.append(content.closest('.panel'));
  const groups = document.createElement('div');
  groups.className = 'zte-key-groups';
  const group = (title, control, description) => {
    const section = document.createElement('section');
    const heading = document.createElement('h3');
    heading.textContent = title;
    section.append(heading, control);
    tip(section, description);
    groups.append(section);
  };
  const blockSIM = document.createElement('input');
  blockSIM.type = 'checkbox';
  blockSIM.setAttribute('role', 'switch');
  const select = document.createElement('select');
  select.append(new Option('长按 5 秒重启', 'restart'), new Option('停用按键', 'blocked'));
  blockSIM.disabled = select.disabled = true;
  group('电源键', switchRow('屏蔽双击切卡', blockSIM), '短按交由系统。按住至少 3 秒后松手关机，持续按住 5 秒重启。');
  const wifiMode = field('Wi‑Fi 键行为', themedSelect(select, '读取策略'));
  wifiMode.classList.add('zte-inline-picker');
  group('Wi‑Fi 键', wifiMode, '已屏蔽切换 Wi‑Fi 频段。重启模式仅响应持续按住 5 秒。');
  content.append(groups);
  const {action,status,available} = zteSettingActions(groups);
  const apply = (data, saved = false) => {
    blockSIM.disabled = select.disabled = !data.active;
    syncValue(blockSIM, data.blockSIMSwitch, saved);
    syncValue(select, data.secondary, saved);
    syncPickers.get(select)?.();
    available(save, data.active);
    if (!data.active) setText(status, '物理按键控制未启用');
  };
  let saving = false;
  const save = action('保存设置', async () => {
    saving = blockSIM.disabled = select.disabled = true;
    syncPickers.get(select)?.();
    try {
      apply(await (await post('device/keys', {blockSIMSwitch:blockSIM.checked, secondary:select.value})).json(), true);
      if (save.dataset.unavailable === 'true') throw new Error('物理按键控制未启用');
      return '物理按键设置已应用';
    } finally {
      saving = false;
      if (save.dataset.unavailable !== 'true') blockSIM.disabled = select.disabled = false;
      syncPickers.get(select)?.();
    }
  }, true);
  readCard(content, 'device/keys', data => {
    if (!saving) {
      apply(data);
      if (data.active && status.textContent === '物理按键控制未启用') setText(status, '');
    }
  }, status);
}

function mountZTEPanelPassword(page) {
  if (document.documentElement.dataset.zteInstallFormat !== 'APK' || !page.querySelector('#advanced-password')) return;
  const content = zteSettingsCard(page, 'password', '面板密码');
  if (!content) return;
  const summary = document.createElement('p');
  summary.className = 'field-note';
  const fields = document.createElement('div');
  fields.className = 'advanced-fields';
  const secret = (title, autocomplete) => {
    const input = document.createElement('input');
    input.type = 'password';
    input.autocomplete = autocomplete;
    input.required = true;
    fields.append(field(title, input));
    return input;
  };
  const factory = secret('当前原厂管理员密码', 'off');
  const next = secret('新面板密码（8 至 64 字节）', 'new-password');
  const confirm = secret('确认新面板密码', 'new-password');
  content.append(summary, fields);
  tip(content, '与 APK 共用独立面板密码。验证后加密保存原厂凭据，原厂密码保持不变。保存后所有网页会话将退出。');
  const {action, status, available} = zteSettingActions(content);
  const save = action('保存面板密码', async () => {
    const value = next.value;
    const length = new TextEncoder().encode(value).length;
    if (!factory.value) throw new Error('请输入当前原厂管理员密码');
    if (length < 8 || length > 64 || value.trim() !== value || value === factory.value) {
      throw new Error('请使用不同于原厂密码的 8 至 64 字节密码，首尾不能有空格');
    }
    if (value !== confirm.value) throw new Error('两次输入的面板密码不一致');
    await post('device/panel-password', {action:'save', factory:factory.value, newPassword:value, confirm:confirm.value});
    factory.value = next.value = confirm.value = '';
    signingOut = true;
    available(save, false);
    setTimeout(finishSignOut, 900);
    return '请使用新面板密码重新登录';
  }, true);
  readCard(content, 'device/panel-password', data => {
    setText(summary, data.customPassword ? '已使用独立面板密码' : '当前使用原厂管理员密码');
    available(save, true);
  }, status, {action:'status'});
}

function mountZTEDeviceSettings(page) {
  mountZTEPanelPassword(page);
  const system = page.querySelector('#advanced-system');
  if (system) {
    mountZTEPhysicalKeys(page);
    const usb = zteSettingsCard(page, 'usb', 'USB 连接');
    if (usb) {
      const mode = document.createElement('select');
      const modes = {charge:'仅充电',files:'文件传输（MTP）',network:'USB 上网',adb:'有线 ADB'};
      mode.append(...Object.entries(modes).map(([value, label]) => new Option(label, value)));
      const protocol = document.createElement('select');
      protocol.append(new Option('CDC-ECM','ecm'), new Option('RNDIS','rndis'));
      const rndis = protocol.options[1];
      const protocolField = field('USB 网络协议', themedSelect(protocol, '选择协议'));
      const current = document.createElement('p');
      current.className = 'field-note';
      const controls = document.createElement('div');
      controls.className = 'zte-device-setting-fields';
      const modeField = field('工作模式', themedSelect(mode, '选择 USB 模式'));
      controls.append(modeField, protocolField);
      usb.append(controls, current);
      const updateProtocol = () => { protocolField.hidden = mode.value !== 'network'; };
      mode.addEventListener('change', updateProtocol);
      const {action,status,available} = zteSettingActions(controls);
      const show = (data, saved = false) => {
        rndis.disabled = data.rndisAvailable === false;
        if (rndis.disabled && protocol.value === 'rndis') syncValue(protocol, 'ecm', true);
        const functions = [data.protocol?.toUpperCase(), data.functions?.includes('mtp') && 'MTP', data.adb && 'ADB'].filter(Boolean);
        setText(current, data.role === 'host' ? 'USB 正在连接扩展设备' : modes[data.mode] ?
          (functions.length ? '已启用 ' + functions.join(' · ') : '当前 ' + modes[data.mode]) +
          (data.link === true ? ' · 网卡已连通' : data.link === false ? ' · 等待有线链路' : '') : 'USB 模式读取中');
        const selectedMode = data.selectedMode || data.mode;
        if (modes[selectedMode]) syncValue(mode, selectedMode, saved);
        if (data.protocol === 'ecm' || (data.protocol === 'rndis' && !rndis.disabled)) syncValue(protocol, data.protocol, saved);
        syncPickers.get(mode)?.();
        syncPickers.get(protocol)?.();
        updateProtocol();
      };
      const save = action('应用模式', async () => {
        const state = await (await post('usb',{action:'apply',mode:mode.value,protocol:protocol.value})).json();
        show(state, true);
        return state.link === false ? '模式已切换，等待有线链路' : 'USB 模式已生效';
      }, true);
      readCard(usb, 'usb', data => {
        show(data);
        available(save, data.role !== 'host' && Boolean(data.mode));
      }, status);
      tip(usb, '文件传输、有线上网和 ADB 可共存。仅充电会断开 USB 数据。当前固件使用 CDC-ECM 上网。');
      page.querySelector('#zte-device-settings-device')?.prepend(usb.closest('.panel'));
    }
    if (!page.querySelector('#zte-ota-protection')) system.after(otaProtectionPanel());
    if (!page.querySelector('#zte-module-update')) {
      page.querySelector('#zte-ota-protection').after(moduleUpdatePanel(), devicePermissionPanel());
    }
    if (!page.querySelector('#zte-reboot-schedule')) {
      (page.querySelector('#zte-usb') || system).after(rebootSchedulePanel(),rebootHistoryPanel());
    }
  }
  if (page.querySelector('#advanced-system')) {
    const content = zteSettingsCard(page, 'system', '电源设置');
    if (content) {
      const summary = document.createElement('p');
      summary.className = 'field-note';
      const mode = document.createElement('select');
      mode.append(new Option('普通模式','0'),new Option('性能模式','1'));
      const controls = document.createElement('div');
      controls.className = 'zte-device-power-controls';
      const modeField = field('原厂性能模式', themedSelect(mode,'读取设置'));
      controls.append(modeField);
      content.append(controls);
      const {action,status,available} = zteSettingActions(controls);
      controls.insertBefore(summary, status);
      const request = async fields => (await post('device/settings',fields)).json();
      const show = (data, saved = false) => {
        const standby = data.standby === '0' ? '热点始终开启' : data.standby ? '热点休眠 ' + data.standby + ' 分钟' : '';
        summary.textContent = [data.model, standby].filter(Boolean).join(' · ');
        syncValue(mode, data.performance, saved);
        syncPickers.get(mode)?.();
      };
      const save = action('应用模式', async () => { show(await request({action:'performance',value:mode.value}), true); return '原厂已确认模式'; }, true);
      readCard(content, 'device/settings', data => {
        show(data);
        available(save, ['0','1'].includes(String(data.performance)));
      }, status);
    }
  }
  if (page.querySelector('#advanced-logs')) {
    const content = zteSettingsCard(page, 'logs', '设备日志');
    if (content) {
      const layout = document.createElement('div');
      layout.className = 'zte-log-actions';
      content.append(layout);
      const {action,status,available} = zteSettingActions(layout);
      layout.prepend(status);
      const capture = async command => (await post('stock/set',{cmd:401,zte_logger_status:command})).json();
      const apply = state => {
        available(start, !state.captureActive);
        available(stop, state.captureActive === true);
        return state.captureActive ? '正在采集 Android 系统日志' : '未在采集';
      };
      const start = action('开始采集',async () => apply(await capture('start')));
      const stop = action('停止采集',async () => {apply(await capture('stop'));return '采集已保存，可下载 ZIP';});
      const download = action('下载日志',async () => {
        const data = await (await post('maintenance/download',{kind:'logs'})).json();
        const bytes = Uint8Array.from(atob(data.base64),char=>char.charCodeAt(0));
        const link = document.createElement('a');
        link.href = URL.createObjectURL(new Blob([bytes],{type:'application/zip'}));
        link.download = data.filename;
        link.click();
        setTimeout(()=>URL.revokeObjectURL(link.href),1000);
      });
      download.disabled = false;
      readCard(content, 'stock/query', state => setText(status, apply(state)), status, {cmd:403});
    }
  }
}

function devicePermissionPanel() {
  const card = block('运行权限', 'permissions', true);
  card.id = 'zte-device-permissions';
  const rows = card.querySelector('.advanced-content');
  const report = document.createElement('div');
  const check = actionButton('检查权限');
  check.disabled = false;
  const actions = document.createElement('div');
  actions.className = 'advanced-actions';
  actions.append(check);
  rows.append(actions, report);
  tip(rows, '仅检查服务进程对系统文件和工具的访问权限。不会读取短信内容或修改设备设置。');
  check.addEventListener('click', async () => {
    check.disabled = true;
    report.replaceChildren();
    try {
      const data = await (await post('device/permissions', {})).json();
      tip(report, [data.mode, data.root ? '已获得 Root' : '无 Root 权限',
        data.dnsOverlay ? '热点配置已挂载' : '未检测到热点配置挂载'].join(' · '));
      for (const [key, label] of [['denied','访问受限'], ['missing','未检测到'], ['available','可访问']]) {
        if (data[key]?.length) tip(report, label + ' · ' + data[key].join('、'));
      }
    } catch (error) {
      tip(report, error.message);
    } finally {
      check.disabled = false;
    }
  });
  return card;
}

function moduleUpdatePanel() {
  const card = block('模块更新', 'module-update');
  card.id = 'zte-module-update';
  const rows = card.querySelector('.advanced-content');
  const versions = document.createElement('p');
  versions.className = 'field-note';
  const select = document.createElement('select');
  select.append(new Option('自动 · 国内优先', 'auto'), new Option('国内镜像', 'domestic'), new Option('GitHub', 'github'));
  const check = actionButton('检查更新');
  const install = actionButton('安装更新');
  const apply = actionButton('立即应用');
  apply.hidden = true;
  check.disabled = install.disabled = apply.disabled = select.disabled = true;
  const status = document.createElement('output');
  status.setAttribute('aria-live', 'polite');
  const controls = document.createElement('div');
  controls.className = 'zte-module-update-controls';
  const picker = themedSelect(select, '选择更新源');
  picker.querySelector('button').setAttribute('aria-label', '更新源');
  const actions = document.createElement('div');
  actions.className = 'advanced-actions';
  actions.append(check, install, apply);
  controls.append(field('更新源', picker), actions);
  const automatic = document.createElement('input');
  automatic.type = 'checkbox';
  automatic.setAttribute('role', 'switch');
  automatic.disabled = true;
  rows.append(versions, controls, switchRow('每天自动检查并安装更新', automatic), status);
  const updateTip = tip(rows, '手动和自动安装都只暂存模块，不会重启设备。仅包含控制台改动时可手动立即应用。');
  let state, timer, requesting = false, operation = '', reconnectUntil = 0, installingCode = 0;
  const retry = () => { timer = setTimeout(() => { if (card.isConnected) void request(); }, 1500); };
  const request = async (action = '', fields = {}) => {
    if (requesting || !card.isConnected) return;
    clearTimeout(timer);
    requesting = true;
    automatic.disabled = check.disabled = install.disabled = apply.disabled = true;
    if (action) {
      operation = action;
      select.disabled = true;
      syncPickers.get(select)?.();
      showSaveResult(status, 'pending', '', {check:'检查', install:'安装', apply:'应用', automatic:'保存'}[action]);
      if (action === 'apply') reconnectUntil = Date.now() + 240000;
      if (action === 'install' && state?.apk) installingCode = fields.versionCode;
    }
    try {
      state = await (await post('device/module-update', {action, ...fields})).json();
      automatic.checked = state.automatic;
      if (state.apk) {
        setText(card.querySelector('h2'), '应用更新');
        setText(updateTip, '手动和自动更新均覆盖安装同签名 APK，只重启控制台服务，无需重启设备。');
        if (['downloading','staging','restarting'].includes(state.phase)) installingCode = state.latest?.versionCode || installingCode;
        if (installingCode && state.current.versionCode >= installingCode) return location.reload();
        if (state.error) installingCode = 0;
      }
      syncValue(select, state.source, Boolean(action));
      const newest = state.latest?.version;
      const pending = state.pending?.version;
      const origin = state.latest?.source === 'domestic' ? '国内镜像' : 'GitHub';
      setText(versions, [
        state.installFormat && '当前运行方式：' + state.installFormat,
        state.current.version && '当前版本 v' + state.current.version,
        newest && '源版本 v' + newest + ' · ' + origin,
        pending && '待重启 v' + pending,
      ].filter(Boolean).join(' · '));
      const applying = state.hotPhase === 'applying' || state.phase === 'restarting';
      const busy = applying || ['checking', 'downloading', 'staging'].includes(state.phase);
      const change = operation === 'install' ? '安装' : '检查';
      if (applying) {
        if (!reconnectUntil) reconnectUntil = Date.now() + 240000;
        if (Date.now() >= reconnectUntil) throw new Error('请重新打开应用确认版本');
        setText(status, '正在切换控制台，连接恢复后自动核对');
        retry();
      } else if (busy) {
        setText(status, {checking:'正在检查更新', downloading:'正在下载并校验安装包', staging:state.apk ? 'Android 正在安装更新' : 'Magisk 正在暂存更新'}[state.phase]);
        retry();
      } else if (state.error) showSaveResult(status, 'error', state.error, '更新');
      else if (state.hotPhase === 'applied' && !pending && (operation === 'apply' || !newest)) {
        if (operation === 'apply') location.reload();
        else setText(status, '新版控制台已生效');
      } else if (state.hotPhase === 'failed' && pending) showSaveResult(status, 'error', state.hotNotice, '应用');
      else if (state.hotReady) setText(status, state.hotBlocker || '已核对暂存文件，可立即重启控制台并应用');
      else if (pending) setText(status, state.hotNotice || '新版已暂存，设备重启后生效');
      else if (newest) showSaveResult(status, 'success', state.available ? '有可用更新' : '当前版本无需更新', change);
      else setText(status, '');
      if (installingCode && busy && !reconnectUntil) reconnectUntil = Date.now() + 840000;
      if (!applying && !installingCode) reconnectUntil = 0;
      automatic.disabled = select.disabled = check.disabled = busy;
      install.disabled = busy || !state.available || select.value !== state.source;
      apply.hidden = state.apk || (!state.hotReady && !applying);
      apply.disabled = busy || !state.hotReady || Boolean(state.hotBlocker);
    } catch (error) {
      if (Date.now() < reconnectUntil && (!error.status || error.status >= 500)) {
        setText(status, '正在等待控制台恢复连接');
        retry();
      } else {
        reconnectUntil = 0;
        showSaveResult(status, 'error', error, operation === 'apply' ? '应用' : '更新');
        automatic.checked = Boolean(state?.automatic);
        automatic.disabled = !state;
        select.disabled = check.disabled = false;
        apply.disabled = !state?.hotReady || Boolean(state.hotBlocker);
      }
    } finally {
      requesting = false;
      syncPickers.get(select)?.();
    }
  };
  select.addEventListener('change', () => {
    install.disabled = !state?.available || select.value !== state.source;
  });
  automatic.addEventListener('change', async () => {
    const enabled = automatic.checked;
    const message = state.apk ? '每天自动下载并安装新版 APK？控制台服务会短暂中断，设备不会重启。'
      : '每天自动下载并暂存新版模块？设备不会自动重启。';
    if (enabled && !await confirmAction(message)) {
      automatic.checked = false;
      return;
    }
    await request('automatic', {source:select.value, enabled});
  });
  check.addEventListener('click', () => void request('check', {source:select.value}));
  install.addEventListener('click', async () => {
    const {source, latest} = state;
    if (!await confirmAction(state.apk ? '安装应用 v' + latest.version + '？控制台连接会短暂中断。' : '暂存 v' + latest.version + '？安装后将检查是否可立即应用。')) return;
    void request('install', {source, versionCode:latest.versionCode});
  });
  apply.addEventListener('click', async () => {
    if (!state?.hotReady || !state.pending?.versionCode) return;
    const {version, versionCode} = state.pending;
    if (!await confirmAction('立即应用 v' + version + '？控制台连接会短暂中断。')) return;
    void request('apply', {confirmed:true, versionCode});
  });
  void registerRefresh(card, () => request())();
  return card;
}

function otaProtectionPanel() {
  const card = block('系统 OTA', 'ota-protection');
  card.id = 'zte-ota-protection';
  const rows = card.querySelector('.advanced-content');
  const toggle = document.createElement('input');
  toggle.type = 'checkbox';
  toggle.setAttribute('role', 'switch');
  toggle.disabled = true;
  const feedback = document.createElement('output');
  feedback.setAttribute('aria-live', 'polite');
  const row = switchRow('禁止系统 OTA 更新', toggle);
  row.insertBefore(feedback, row.lastElementChild);
  rows.append(row);
  let saving = false;
  const show = data => {
    toggle.checked = data.enabled;
    toggle.disabled = false;
    setText(feedback, data.error || (data.enabled ? (data.blocked ? '系统 OTA 已屏蔽' : '等待系统确认') : 'OTA 屏蔽已关闭'));
  };
  const refresh = readCard(card, 'device/ota', data => { if (!saving) show(data); }, feedback);
  toggle.addEventListener('change', async () => {
    const enabled = toggle.checked;
    saving = toggle.disabled = true;
    try {
      show(await (await post('device/ota', {enabled})).json());
      setTimeout(() => { if (card.isConnected) void refresh(); }, 1200);
    } catch (error) {
      toggle.checked = !enabled;
      setText(feedback, error.message);
    } finally { saving = toggle.disabled = false; }
  });
  return card;
}

function rebootHistoryPanel() {
  const card = block('重启历史','reboot-history');
  card.id = 'zte-reboot-history';
  const rows = card.querySelector('.advanced-content');
  const status = document.createElement('p');
  status.className = 'field-note';
  const refreshButton = actionButton('刷新记录');
  const list = document.createElement('ol');
  list.className = 'zte-reboot-events';
  const more = actionButton('展开全部');
  more.hidden = true;
  let expanded = false;
  const toggle = () => {
    list.classList.toggle('zte-expanded',expanded);
    more.setAttribute('aria-expanded',String(expanded));
    setText(more, expanded ? '收起记录' : '展开全部');
  };
  more.addEventListener('click', () => { expanded = !expanded; toggle(); });
  rows.append(status,refreshButton,list,more);
  const refresh = readCard(card,'device/reboot-history',({events,zone}) => {
    setText(status,events.length ? zone + ' · 最近 ' + events.length + ' 条系统记录' : '未读取到重启记录，请检查系统日志权限');
    list.replaceChildren(...events.map(event => {
      const item = document.createElement('li');
      const time = document.createElement('time');
      time.textContent = event.time;
      const reason = document.createElement('strong');
      reason.textContent = event.reason;
      const detail = document.createElement('span');
      detail.textContent = event.source + ' · ' + (event.process ? '发起程序 ' + event.process : '发起程序未记录');
      item.append(time,reason,detail);
      return item;
    }));
    more.hidden = events.length <= 4;
    toggle();
  },status);
  refreshButton.addEventListener('click',() => void refresh());
  return card;
}

function rebootSchedulePanel() {
  const card = block('定时重启', 'reboot-schedule');
  card.id = 'zte-reboot-schedule';
  const rows = card.querySelector('.advanced-content');
  const form = document.createElement('form');
  const controls = document.createElement('fieldset');
  controls.className = 'zte-device-setting-fields';
  controls.disabled = true;
  const enabled = document.createElement('input');
  enabled.type = 'checkbox';
  enabled.setAttribute('role', 'switch');
  const mode = document.createElement('select');
  for (const [key, label] of [
    ['once','指定日期和时间'],
    ['month','每月'],
    ['week','每周'],
    ['day','每天'],
    ['days','每隔 N 天'],
    ['hour','每小时'],
    ['minute','每隔 N 分钟'],
  ]) {
    mode.add(new Option(label, key));
  }
  const weekday = document.createElement('select');
  ['周日','周一','周二','周三','周四','周五','周六'].forEach((label, index) => {
    weekday.add(new Option(label, String(index)));
  });
  const number = (min, max) => {
    const input = document.createElement('input');
    input.type = 'number';
    input.min = min;
    input.max = max;
    input.step = 1;
    return input;
  };
  const clock = label => {
    const group = document.createElement('div');
    group.className = 'field zte-schedule-clock';
    group.setAttribute('role', 'group');
    group.setAttribute('aria-label', label);
    const caption = document.createElement('span');
    caption.textContent = label;
    group.append(caption);
    const parts = [24, 60].map((count, index) => {
      const select = document.createElement('select');
      for (let i = 0; i < count; i++) {
        const value = String(i).padStart(2, '0');
        select.add(new Option(value, value));
      }
      const picker = themedSelect(select, '');
      const button = picker.querySelector('button');
      const announce = () => button.setAttribute('aria-label', (index ? '分钟 ' : '小时 ') + select.value);
      select.addEventListener('change', announce);
      group.append(picker);
      return {select, announce};
    });
    return {
      group,
      inputs: parts.map(({select}) => select),
      value: () => parts.map(({select}) => select.value).join(':'),
      read(value, force) {
        const numbers = (value || '03:00').split(':');
        parts.forEach(({select, announce}, index) => {
          syncValue(select, numbers[index], force);
          announce();
        });
      },
    };
  };
  const date = document.createElement('input');
  date.type = 'date';
  const once = clock('指定时间');
  const time = clock('重启时间');
  const day = number(1, 31), days = number(1, 365), minute = number(0, 59), interval = number(1, 1440);
  const options = [
    [field('指定日期', date), [date], ['once']],
    [once.group, once.inputs, ['once']],
    [field('每月第几日', day), [day], ['month']],
    [field('星期', themedSelect(weekday, '')), [weekday], ['week']],
    [field('间隔天数', days), [days], ['days']],
    [time.group, time.inputs, ['month','week','day','days']],
    [field('每小时第几分钟', minute), [minute], ['hour']],
    [field('间隔分钟数', interval), [interval], ['minute']],
  ];
  const modeField = field('重启周期', themedSelect(mode, '请选择周期'));
  const save = actionButton('保存计划');
  save.type = 'submit';
  const feedback = document.createElement('output');
  feedback.setAttribute('aria-live', 'polite');
  const status = document.createElement('p');
  status.className = 'field-note';
  controls.append(switchRow('启用定时重启', enabled), modeField, ...options.map(([node]) => node), save, feedback);
  form.append(controls, status);
  rows.append(form);
  const showFields = () => {
    for (const [node, inputs, visible] of options) {
      node.hidden = !visible.includes(mode.value);
      for (const input of inputs) {
        input.disabled = node.hidden;
        input.required = enabled.checked && !node.hidden;
        syncPickers.get(input)?.();
      }
    }
  };
  showFields();
  mode.addEventListener('change', showFields);
  enabled.addEventListener('change', showFields);
  const apply = (data, force = false) => {
    const {rule} = data;
    const [dateValue, onceTime] = (rule.dateTime || '').split('T');
    for (const [input, value] of [
      [enabled, rule.enabled],
      [mode, rule.mode || 'day'],
      [date, dateValue],
      [day, rule.day || 1],
      [weekday, String(rule.weekday ?? 1)],
      [days, rule.mode === 'days' && rule.interval ? rule.interval : 7],
      [minute, rule.minute ?? 0],
      [interval, rule.mode === 'minute' && rule.interval ? rule.interval : 60],
    ]) {
      syncValue(input, value, force);
      syncPickers.get(input)?.();
    }
    once.read(onceTime, force);
    time.read(rule.time, force);
    showFields();
    setText(status, [
      `设备时区 ${data.zone}`,
      data.nextAt ? `下次 ${data.nextAt}` : (rule.enabled ? '' : '定时重启已关闭'),
      data.factoryAlarm ? `原厂闹钟仍待触发 ${data.factoryAlarm}（保存后自动关闭）` : '',
      data.result,
      data.lastAt ? `上次请求 ${data.lastAt}` : '',
    ].filter(Boolean).join(' · '));
  };
  let saving = false;
  readCard(card, 'device/reboot-schedule', data => {
    if (saving) return;
    apply(data);
    controls.disabled = false;
  }, feedback);
  form.addEventListener('submit', async event => {
    event.preventDefault();
    if (saving) return;
    const dateTime = date.value ? date.value + 'T' + once.value() : '';
    const rule = {
      enabled:enabled.checked,
      mode:mode.value,
      dateTime,
      time:time.value(),
      day:day.valueAsNumber,
      weekday:Number(weekday.value),
      minute:minute.valueAsNumber,
      interval:mode.value === 'days' ? days.valueAsNumber : interval.valueAsNumber,
    };
    saving = controls.disabled = true;
    showSaveResult(feedback, 'pending');
    try {
      apply(await (await post('device/reboot-schedule', rule)).json(), true);
      showSaveResult(feedback, 'success', '定时重启计划已更新');
    } catch (error) { showSaveResult(feedback, 'error', error); }
    finally { saving = controls.disabled = false; }
  });
  return card;
}

function sshPanel() {
  const card = block('SSH 服务', 'ssh-service');
  card.classList.add('zte-ssh-service');
  const content = card.querySelector('.advanced-content');
  const status = document.createElement('p');
  status.setAttribute('aria-live', 'polite');
  status.textContent = '正在读取 SSH 状态';
  const connection = document.createElement('code');
  connection.hidden = true;
  const fingerprint = document.createElement('p');
  fingerprint.className = 'field-note';
  fingerprint.hidden = true;
  const start = actionButton('启动 SSH');
  const stop = actionButton('停止 SSH');
  const operations = document.createElement('div');
  operations.className = 'advanced-actions';
  operations.append(start, stop);
  const form = document.createElement('form');
  const fields = document.createElement('fieldset');
  fields.className = 'advanced-fields';
  const port = document.createElement('input');
  port.id = 'zte-ssh-port';
  port.type = 'number';
  port.min = '1';
  port.max = '65535';
  port.required = true;
  const passwordInput = document.createElement('input');
  passwordInput.type = 'password';
  passwordInput.autocomplete = 'new-password';
  passwordInput.minLength = 8;
  passwordInput.maxLength = 256;
  const autoStart = document.createElement('input');
  autoStart.type = 'checkbox';
  const clearPassword = document.createElement('input');
  clearPassword.type = 'checkbox';
  const clear = switchRow('清除密码', clearPassword);
  clearPassword.setAttribute('aria-label', '清除已保存的 SSH 密码');
  clear.title = '保存配置后清除已保存的 SSH 密码';
  clear.hidden = true;
  const keys = document.createElement('textarea');
  keys.rows = 3;
  keys.placeholder = '每行一个 OpenSSH 公钥';
  keys.spellcheck = false;
  const ca = document.createElement('textarea');
  ca.rows = 3;
  ca.placeholder = '每行一个用于签发 root 证书的 CA 公钥';
  ca.spellcheck = false;
  const save = actionButton('保存配置');
  save.type = 'submit';
  const feedback = document.createElement('output');
  feedback.setAttribute('aria-live', 'polite');
  clearPassword.addEventListener('change', () => {
    passwordInput.disabled = clearPassword.checked;
    setText(feedback, clearPassword.checked ? '保存配置后清除 SSH 密码' : '');
  });
  const settingsActions = document.createElement('div');
  settingsActions.className = 'zte-ssh-settings-actions';
  const startupActions = document.createElement('div');
  startupActions.className = 'zte-ssh-startup-actions';
  startupActions.append(switchRow('开机自启', autoStart), save);
  settingsActions.append(clear, startupActions);
  fields.append(field('监听端口', port), field('SSH 密码（可选）', passwordInput),
    field('允许登录的公钥', keys), field('信任的证书 CA 公钥', ca), settingsActions);
  form.append(fields, feedback);
  content.append(workspaceSummary('连接状态', status, connection, fingerprint), operations, form);
  tip(content, 'SSH 和 SFTP 使用相同的账户、端口和登录方式。密码登录使用在这里保存的 SSH 密码。');

  let running = false;
  let ready = false;
  let busy = false;
  let timer;
  let requestID = 0;
  const sync = () => {
    fields.disabled = busy || !ready;
    setText(start, running ? '已启动' : '启动 SSH');
    start.classList.toggle('zte-connected', running);
    start.disabled = busy || !ready || running;
    stop.disabled = busy || !ready || !running;
  };
  const readStatus = registerRefresh(card, () => update(), () => update('', {}, true));
  const poll = () => {
    clearTimeout(timer);
    if (!canPoll(card, poll)) return;
    timer = setTimeout(() => {
      if (!canPoll(card, poll)) return;
      if (busy) poll();
      else void readStatus(true);
    }, 5000);
  };
  async function update(action = '', values = {}, background = false) {
    if (busy) return;
    const id = ++requestID;
    const populate = !ready || action === 'save';
    if (action || populate) {
      busy = true;
      if (action === 'save') showSaveResult(feedback, 'pending');
      else if (action) setText(feedback, '');
      sync();
    }
    try {
      const data = await (await post('ssh', {action, ...values, ...(background ? {statusOnly:true} : {})})).json();
      if (id !== requestID || !card.isConnected) return false;
      ready = true;
      running = data.running;
      setText(status, running ? 'SSH 已启动 · 端口 ' + data.port : 'SSH 已停止');
      const host = location.hostname.replace(/^\[|\]$/g, '');
      setText(connection, 'ssh -p ' + data.port + ' ' + data.username + '@' + host +
        '\nsftp -P ' + data.port + ' ' + data.username + '@' + location.hostname);
      connection.hidden = !running;
      if (!background) {
        setText(fingerprint, data.fingerprint ? '主机指纹 ' + data.fingerprint : '');
        fingerprint.hidden = !data.fingerprint;
        syncValue(port, data.port, populate);
        syncValue(keys, data.authorizedKeys, populate);
        syncValue(ca, data.trustedCA, populate);
        syncValue(autoStart, data.autoStart, populate);
      }
      if (populate) {
        passwordInput.value = '';
        passwordInput.placeholder = data.passwordSet ? '留空保留已设置的密码' : '留空可仅用公钥或证书';
        clearPassword.checked = false;
        passwordInput.disabled = false;
        clear.hidden = !data.passwordSet;
      }
      if (action === 'save') showSaveResult(feedback, 'success', data.message);
      else if (action || populate) setText(feedback, data.message || '');
    } catch (err) {
      if (id !== requestID) return;
      if (!ready) {
        status.textContent = 'SSH 状态读取中';
        running = false;
        connection.hidden = true;
      }
      if (action === 'save') showSaveResult(feedback, 'error', err);
      else if (action || !background && !feedback.querySelector('.zte-save-result')) setText(feedback, err.message);
      return false;
    } finally {
      if (id === requestID) {
        busy = false;
        sync();
        poll();
      }
    }
  }
  start.addEventListener('click', () => void update('start'));
  stop.addEventListener('click', () => void update('stop'));
  form.addEventListener('submit', event => {
    event.preventDefault();
    event.stopPropagation();
    void update('save', {
      port: port.valueAsNumber, autoStart: autoStart.checked,
      sshPassword: clearPassword.checked ? '' : passwordInput.value, clearPassword: clearPassword.checked,
      authorizedKeys: keys.value, trustedCA: ca.value,
    });
  });
  void readStatus();
  return card;
}

let zteHotspotLocLeafletLoad;

function ensureZteHotspotLocLeaflet() {
  if (globalThis.L) return Promise.resolve();
  if (zteHotspotLocLeafletLoad) return zteHotspotLocLeafletLoad;
  zteHotspotLocLeafletLoad = (async () => {
    if (!document.querySelector('link[data-zte-console-map]')) {
      const link = document.createElement('link');
      link.rel = 'stylesheet';
      link.href = '/pkg/zte-map/leaflet.css';
      link.dataset.zteConsoleMap = '1';
      document.head.append(link);
    }
    await new Promise((resolve, reject) => {
      const script = document.createElement('script');
      script.src = '/pkg/zte-map/leaflet.js';
      script.onload = resolve;
      script.onerror = () => reject(new Error('无法加载地图组件'));
      document.head.append(script);
    });
    L.Icon.Default.mergeOptions({
      iconUrl: '/pkg/zte-map/images/marker-icon.png',
      iconRetinaUrl: '/pkg/zte-map/images/marker-icon-2x.png',
      shadowUrl: '/pkg/zte-map/images/marker-shadow.png',
      iconSize: [25, 41],
      iconAnchor: [12, 41],
      popupAnchor: [1, -34],
      shadowSize: [41, 41],
      shadowAnchor: [12, 41],
    });
  })();
  return zteHotspotLocLeafletLoad;
}

function zteHotspotLocPreferGaode(lat, lon) {
  return lat >= 18 && lat <= 54 && lon >= 73 && lon <= 135;
}

function zteHotspotLocPinIcon() {
  return L.icon({
    iconUrl: '/pkg/zte-map/images/marker-icon.png',
    iconRetinaUrl: '/pkg/zte-map/images/marker-icon-2x.png',
    shadowUrl: '/pkg/zte-map/images/marker-shadow.png',
    iconSize: [25, 41],
    iconAnchor: [12, 41],
    popupAnchor: [1, -34],
    shadowSize: [41, 41],
    shadowAnchor: [12, 41],
  });
}

function zteHotspotLocPanels() {
  const sideColumn = document.createElement('div');
  sideColumn.className = 'zte-card-column zte-hotspot-loc-side';
  const card = block('基站定位服务', 'zte-hotspot-loc-service');
  card.classList.add('zte-hotspot-loc-service');
  const content = card.querySelector('.advanced-content');
  const status = document.createElement('p');
  status.setAttribute('aria-live', 'polite');
  status.textContent = '正在读取定位改写状态';
  const hostNote = document.createElement('p');
  hostNote.className = 'field-note';
  const readyBanner = document.createElement('p');
  readyBanner.className = 'zte-hotspot-loc-ready';
  readyBanner.setAttribute('aria-live', 'polite');
  readyBanner.hidden = true;
  const activityNote = document.createElement('p');
  activityNote.className = 'zte-hotspot-loc-activity field-note';
  activityNote.setAttribute('aria-live', 'polite');
  const verifyNote = document.createElement('p');
  verifyNote.className = 'field-note zte-hotspot-loc-verify';
  verifyNote.setAttribute('aria-live', 'polite');
  const start = actionButton('启动透明改写');
  const stop = actionButton('停止');
  const ops = document.createElement('div');
  ops.className = 'advanced-actions';
  ops.append(start, stop);
  const form = document.createElement('form');
  const fields = document.createElement('fieldset');
  fields.className = 'advanced-fields';
  const port = document.createElement('input');
  port.type = 'number';
  port.min = '1';
  port.max = '65535';
  port.required = true;
  const autoStart = document.createElement('input');
  autoStart.type = 'checkbox';
  const saveSettings = actionButton('保存配置');
  saveSettings.type = 'submit';
  const feedback = document.createElement('output');
  feedback.setAttribute('aria-live', 'polite');
  fields.append(field('监听端口', port), switchRow('开机自启', autoStart), saveSettings);
  form.append(fields, feedback);
  content.append(workspaceSummary('服务状态', status, hostNote), readyBanner, activityNote, verifyNote, ops, form);
  tip(content, '仅将 Apple 定位相关域名的 443 流量重定向到本机改写（/clls/wloc），其它网站与应用 HTTPS 直连，不断网。右侧地图选点并保存；境外请用右上角图层切换为 OpenStreetMap。仅适用于未修复 CVE-2026-114015 的 iOS/iPadOS。');
  sideColumn.append(card);

  const dataColumn = document.createElement('div');
  dataColumn.className = 'zte-card-column zte-hotspot-loc-map-column';
  const mapCard = block('地图选点', 'zte-hotspot-loc-map');
  mapCard.classList.add('zte-hotspot-loc-map');
  const mapContent = mapCard.querySelector('.advanced-content');
  const mapWrap = document.createElement('div');
  mapWrap.className = 'zte-hotspot-loc-map-wrap';
  const mapEl = document.createElement('div');
  mapEl.className = 'zte-hotspot-loc-map-surface';
  mapEl.id = 'zte-hotspot-loc-map';
  mapWrap.append(mapEl);
  const searchRow = document.createElement('div');
  searchRow.className = 'zte-hotspot-loc-search';
  const searchInput = document.createElement('input');
  searchInput.type = 'search';
  searchInput.className = 'zte-hotspot-loc-search-input';
  searchInput.placeholder = '深圳湾公园';
  searchInput.autocomplete = 'off';
  const searchBtn = actionButton('搜索');
  searchBtn.type = 'button';
  searchBtn.className = 'button';
  searchBtn.dataset.actionTone = 'blue';
  const searchField = field('地点搜索', searchInput);
  searchField.classList.add('zte-hotspot-loc-search-field');
  searchRow.append(searchField, searchBtn);
  const coordFields = document.createElement('div');
  coordFields.className = 'advanced-fields zte-hotspot-loc-coords';
  const lat = document.createElement('input');
  lat.type = 'number';
  lat.step = 'any';
  lat.min = '-90';
  lat.max = '90';
  lat.placeholder = '22.544577';
  const lon = document.createElement('input');
  lon.type = 'number';
  lon.step = 'any';
  lon.min = '-180';
  lon.max = '180';
  lon.placeholder = '113.941140';
  const acc = document.createElement('input');
  acc.type = 'number';
  acc.min = '1';
  acc.step = '1';
  acc.value = '25';
  const radius = document.createElement('input');
  radius.type = 'number';
  radius.min = '0';
  radius.step = '1';
  radius.value = '0';
  coordFields.append(
    field('纬度 (WGS84)', lat),
    field('经度 (WGS84)', lon),
    field('精度（米）', acc),
    field('扰动半径（米，0=关闭）', radius));
  const targetActions = document.createElement('div');
  targetActions.className = 'advanced-actions';
  const saveTarget = actionButton('保存坐标');
  saveTarget.type = 'button';
  const queryTarget = actionButton('查询当前');
  queryTarget.type = 'button';
  queryTarget.classList.add('quiet');
  const clearTarget = actionButton('清除坐标');
  clearTarget.type = 'button';
  clearTarget.classList.add('quiet');
  const clearLog = actionButton('清除日志');
  clearLog.type = 'button';
  clearLog.classList.add('quiet');
  targetActions.append(saveTarget, queryTarget, clearTarget, clearLog);
  const targetStatus = document.createElement('p');
  targetStatus.className = 'field-note';
  targetStatus.setAttribute('aria-live', 'polite');
  const logDetails = document.createElement('details');
  logDetails.className = 'zte-hotspot-loc-log';
  const logSummary = document.createElement('summary');
  logSummary.textContent = '运行日志';
  const logPre = document.createElement('pre');
  logPre.className = 'zte-hotspot-loc-log-tail';
  logDetails.append(logSummary, logPre);
  logDetails.open = true;
  mapContent.append(mapWrap, searchRow, coordFields, targetActions, targetStatus, logDetails);
  dataColumn.append(mapCard);

  let running = false;
  let ready = false;
  let busy = false;
  let statusTimer;
  let map, marker;
  let osmLayer, gaodeLayer, baseLayer;
  let userPickedBasemap = false;
  let targetHydrated = false;
  let mapInteractUntil = 0;
  let logTimer;
  const DEFAULT_LAT = 22.544577;
  const DEFAULT_LON = 113.94114;
  const markMapInteract = () => { mapInteractUntil = Date.now() + 4000; };

  const parseCoord = input => {
    const raw = String(input.value || '').trim().replace(',', '.');
    if (!raw) return NaN;
    return Number(raw);
  };

  const setCoords = (latV, lonV, digits) => {
    if (!Number.isFinite(latV) || !Number.isFinite(lonV)) return;
    lat.value = digits ? Number(latV).toFixed(digits) : String(latV);
    lon.value = digits ? Number(lonV).toFixed(digits) : String(lonV);
  };

  const syncControls = () => {
    fields.disabled = busy || !ready;
    lat.disabled = lon.disabled = acc.disabled = radius.disabled = busy || !ready;
    searchInput.disabled = searchBtn.disabled = busy || !ready;
    saveTarget.disabled = queryTarget.disabled = clearTarget.disabled = busy || !ready;
    clearLog.disabled = busy || !ready;
    setText(start, running ? '改写运行中' : '启动透明改写');
    start.classList.toggle('zte-connected', running);
    start.disabled = busy || !ready || running;
    stop.disabled = busy || !ready || !running;
  };

  const applyTargetFromServer = (target, moveView = false) => {
    if (!target?.saved) {
      if (!targetHydrated) {
        setCoords(DEFAULT_LAT, DEFAULT_LON, 6);
        updateMarker(false);
      }
      return;
    }
    setCoords(target.latitude, target.longitude, 6);
    if (target.accuracy != null) acc.value = String(target.accuracy);
    if (target.randomRadius != null) radius.value = String(target.randomRadius);
    const latV = Number(target.latitude);
    const lonV = Number(target.longitude);
    if (Number.isFinite(latV) && Number.isFinite(lonV)) autoBasemapFor(latV, lonV);
    updateMarker(moveView && Date.now() > mapInteractUntil);
  };

  const autoBasemapFor = (latV, lonV) => {
    if (!map || userPickedBasemap) return;
    const want = zteHotspotLocPreferGaode(latV, lonV) ? gaodeLayer : osmLayer;
    if (!want || baseLayer === want) return;
    if (baseLayer) map.removeLayer(baseLayer);
    want.addTo(map);
    baseLayer = want;
  };

  const updateMarker = moveView => {
    if (!map || !globalThis.L) return;
    const latV = parseCoord(lat);
    const lonV = parseCoord(lon);
    if (!Number.isFinite(latV) || !Number.isFinite(lonV)) return;
    if (!marker) {
      marker = L.marker([latV, lonV], {icon: zteHotspotLocPinIcon(), draggable: true}).addTo(map);
      marker.on('dragstart', markMapInteract);
      marker.on('dragend', () => {
        const p = marker.getLatLng();
        setCoords(p.lat, p.lng, 6);
      });
    } else marker.setLatLng([latV, lonV]);
    if (moveView && Date.now() > mapInteractUntil) {
      map.setView([latV, lonV], Math.max(map.getZoom(), 14), {animate: false});
    }
  };

  const initMap = async () => {
    if (!mapCard.isConnected || map) return;
    try {
      await ensureZteHotspotLocLeaflet();
      if (!mapCard.isConnected || map) return;
      map = L.map(mapEl, {zoomControl: true, attributionControl: true}).setView([DEFAULT_LAT, DEFAULT_LON], 12);
      osmLayer = L.tileLayer('/pkg/zte-map/tiles/global/{z}/{x}/{y}.png', {
        maxZoom: 19,
        attribution: '&copy; OpenStreetMap &copy; CARTO &copy; Esri',
      });
      gaodeLayer = L.tileLayer('https://webrd0{s}.is.autonavi.com/appmaptile?lang=zh_cn&size=1&scale=1&style=8&x={x}&y={y}&z={z}', {
        subdomains: ['1', '2', '3', '4'],
        maxZoom: 18,
        attribution: '&copy; 高德地图',
      });
      const basemaps = {
        'OpenStreetMap（全球）': osmLayer,
        '高德地图（中国大陆）': gaodeLayer,
      };
      baseLayer = zteHotspotLocPreferGaode(DEFAULT_LAT, DEFAULT_LON) ? gaodeLayer : osmLayer;
      baseLayer.addTo(map);
      L.control.layers(basemaps, null, {position: 'topright'}).addTo(map);
      map.on('baselayerchange', event => {
        baseLayer = event.layer;
        userPickedBasemap = true;
      });
      map.on('click', e => {
        markMapInteract();
        setCoords(e.latlng.lat, e.latlng.lng, 6);
        updateMarker(false);
      });
      map.on('dragstart', markMapInteract);
      map.on('movestart', markMapInteract);
      setTimeout(() => map.invalidateSize(), 120);
      if (!targetHydrated) {
        setCoords(DEFAULT_LAT, DEFAULT_LON, 6);
        updateMarker(false);
      }
    } catch (err) {
      setText(targetStatus, err.message);
    }
  };

  lat.addEventListener('input', () => updateMarker(false));
  lon.addEventListener('input', () => updateMarker(false));

  const geocodeSearch = async () => {
    const q = searchInput.value.trim();
    if (!q) {
      setText(targetStatus, '请输入地点名称，或直接输入「纬度, 经度」');
      return;
    }
    searchBtn.disabled = true;
    setText(targetStatus, '正在搜索…');
    try {
      const data = await (await post('zte-hotspot-loc', {action: 'geocode', q}, 25000)).json();
      const list = data.results;
      if (!Array.isArray(list) || !list.length) throw new Error('未找到匹配地点');
      const hit = list[0];
      const hitLat = Number(hit.lat);
      const hitLon = Number(hit.lon);
      setCoords(hitLat, hitLon, 6);
      userPickedBasemap = false;
      autoBasemapFor(hitLat, hitLon);
      updateMarker(true);
      setText(targetStatus, hit.display_name || '已定位到搜索结果');
    } catch (err) {
      setText(targetStatus, err.message);
    } finally {
      searchBtn.disabled = busy || !ready;
    }
  };
  searchBtn.addEventListener('click', () => void geocodeSearch());
  searchInput.addEventListener('keydown', event => {
    if (event.key === 'Enter') { event.preventDefault(); void geocodeSearch(); }
  });

  const logPlaceholder = () => (
    running
      ? '（尚无流量）启动后应有「透明监听已开启」；iPhone 连热点并刷新定位后会出现「握手成功」「收到定位请求」「定位已改写」。'
      : '（暂无日志）启动透明改写后，事件会写入此处。'
  );

  const renderLogTail = raw => {
    if (!mapCard.isConnected) return;
    const text = typeof raw === 'string' ? raw : '';
    if (!text.trim()) {
      logPre.textContent = logPlaceholder();
      logPre.scrollTop = 0;
      return;
    }
    let lines = text.split(/\r?\n/);
    if (lines.length && lines[lines.length - 1] === '') lines = lines.slice(0, -1);
    logPre.textContent = lines.reverse().join('\n');
    logPre.scrollTop = 0;
  };

  async function fetchLog() {
    if (!canPoll(mapCard, fetchLog)) return;
    try {
      const data = await (await post('zte-hotspot-loc', {action:'log'}, 12000)).json();
      if (mapCard.isConnected) renderLogTail(data.log);
    } catch {
      if (mapCard.isConnected && !logPre.textContent) logPre.textContent = '无法读取日志';
    }
  }

  const scheduleLogPoll = () => {
    clearTimeout(logTimer);
    if (!canPoll(mapCard, scheduleLogPoll)) return;
    if (!running && !logDetails.open) return;
    const ms = running ? 3000 : 8000;
    logTimer = setTimeout(() => void fetchLog().finally(scheduleLogPoll), ms);
  };

  const pollStatus = () => {
    clearTimeout(statusTimer);
    if (!canPoll(mapCard, pollStatus)) return;
    statusTimer = setTimeout(() => void update('', {}, true), running ? 8000 : 5000);
    scheduleLogPoll();
  };

  async function update(action = '', values = {}, background = false) {
    if (busy && !background) return false;
    if (action) busy = true;
    syncControls();
    try {
      const body = action ? {action, ...values} : {action:'status'};
      if (background) body.statusOnly = true;
      const data = await (await post('zte-hotspot-loc', body, 15000)).json();
      if (!card.isConnected && !mapCard.isConnected) return false;
      ready = true;
      running = !!data.running;
      const addr = data.listenAddr ? ` · ${data.listenAddr}` : '';
      setText(status, data.message || data.hint || (running ? `运行中${addr}` : '已停止'));
      setText(hostNote, data.hosts ? `目标域名：${data.hosts}` : '');
      hostNote.hidden = !data.hosts;
      readyBanner.hidden = !data.rewriteReady;
      if (data.rewriteConfirmed) {
        readyBanner.hidden = false;
        setText(readyBanner, '改写已生效：日志已记录对 /clls/wloc 的成功改写。');
        readyBanner.classList.add('zte-hotspot-loc-hit');
      } else {
        readyBanner.classList.remove('zte-hotspot-loc-hit');
        if (data.rewriteReady) {
          setText(readyBanner, '改写已就绪：等待 iPhone 请求定位（见下方命中说明与 iOS 步骤）。');
        }
      }
      setText(activityNote, data.activityHint || '');
      activityNote.hidden = !data.activityHint;
      activityNote.classList.toggle('zte-hotspot-loc-hit', !!data.rewriteConfirmed);
      setText(verifyNote, data.verifyHint || '');
      verifyNote.hidden = !data.verifyHint;
      if (action === 'start' && data.rewriteReady) {
        setText(feedback, '已启动，改写链路就绪。');
      } else if (action === 'start' && data.running) {
        setText(feedback, '已启动。请先在地图保存坐标以完成就绪。');
      } else if (action === 'stop') {
        setText(feedback, '已停止透明改写。');
      }
      if (!background) {
        syncValue(port, data.port, true);
        syncValue(autoStart, data.autoStart, true);
      }
      if (data.target) {
        if (action === 'target') {
          applyTargetFromServer(data.target, values.op === 'query');
          if (values.op === 'save' && data.target.saved) {
            setText(targetStatus, data.target.updatedAt ? `已保存 · ${data.target.updatedAt}` : '坐标已保存');
          } else if (values.op === 'clear') {
            setText(targetStatus, '已清除坐标，设备将恢复真实定位响应');
          } else if (values.op === 'query') {
            setText(targetStatus, data.target.saved ? '已读取设备上的保存坐标' : '设备上尚无保存的坐标');
          }
        } else if (!background && !targetHydrated) {
          targetHydrated = true;
          applyTargetFromServer(data.target, data.target.saved);
          if (data.target.saved) {
            setText(targetStatus, data.target.updatedAt ? `已保存 · ${data.target.updatedAt}` : '已保存');
          } else {
            setText(targetStatus, '点击地图选点，或输入经纬度后保存');
          }
        }
      }
      if (!background || running) void fetchLog();
      if (!map && mapCard.isConnected) void initMap();
      else if (map && !background) map.invalidateSize();
      return true;
    } catch (err) {
      if (!background) {
        if (action === 'target') setText(targetStatus, err.message);
        else setText(feedback, err.message);
      }
      return false;
    } finally {
      busy = false;
      syncControls();
      pollStatus();
    }
  }

  start.addEventListener('click', () => {
    void confirmAction('将启用热点透明 443 改写 Apple 网络定位。请确认仅用于已授权设备。', [
      ['范围', '仅 Apple 定位相关域名'],
      ['影响', '其它热点 HTTPS 不受影响'],
    ]).then(ok => { if (ok) void update('start'); });
  });
  stop.addEventListener('click', () => void update('stop'));
  form.addEventListener('submit', event => {
    event.preventDefault();
    void update('settings', {port: port.valueAsNumber, autoStart: autoStart.checked, enabled: running});
  });
  saveTarget.addEventListener('click', () => {
    const latV = parseCoord(lat);
    const lonV = parseCoord(lon);
    if (!Number.isFinite(latV) || !Number.isFinite(lonV)) {
      setText(targetStatus, '请在地图上选点或填写有效经纬度');
      return;
    }
    void update('target', {
      op: 'save',
      latitude: latV,
      longitude: lonV,
      accuracy: acc.valueAsNumber,
      randomRadius: radius.valueAsNumber,
    });
  });
  queryTarget.addEventListener('click', () => void update('target', {op: 'query'}));
  clearTarget.addEventListener('click', () => void update('target', {op: 'clear'}));
  clearLog.addEventListener('click', () => {
    void confirmAction('清空定位改写运行日志？此操作不可恢复。').then(ok => {
      if (!ok) return;
      void (async () => {
        if (busy) return;
        busy = true;
        syncControls();
        try {
          const data = await (await post('zte-hotspot-loc', {action: 'clear-log'}, 12000)).json();
          if (mapCard.isConnected) {
            renderLogTail(data.log || '');
            setText(targetStatus, '运行日志已清除');
          }
        } catch (err) {
          if (mapCard.isConnected) setText(targetStatus, err.message);
        } finally {
          busy = false;
          syncControls();
        }
      })();
    });
  });

  const boot = () => Promise.all([update(), fetchLog(), initMap()]);
  registerRefresh(mapCard, boot, () => { void fetchLog(); void update('', {}, true); });
  registerRefresh(card, boot, () => void update('', {}, true));
  void boot();
  return [sideColumn, dataColumn];
}

async function copyConsoleText(value, parent) {
  if (navigator.clipboard?.writeText) return navigator.clipboard.writeText(value);
  const temporary = document.createElement('textarea');
  temporary.value = value;
  temporary.style.cssText = 'position:fixed;left:-9999px';
  parent.append(temporary);
  try {
    temporary.select();
    if (!document.execCommand('copy')) throw new Error('无法复制，请选中内容手动复制');
  } finally { temporary.remove(); }
}

function zteFileSharingPanels() {
  const card = block('原厂文件共享', 'zte-file-sharing');
  const body = card.querySelector('.advanced-content');
  const toggle = document.createElement('input');
  toggle.type = 'checkbox';
  toggle.setAttribute('role','switch');
  toggle.disabled = true;
  const row = switchRow('SMB 共享',toggle);
  const status = document.createElement('span');
  status.className = 'zte-smb-state';
  status.setAttribute('aria-live','polite');
  status.textContent = '读取中';
  row.insertBefore(status,row.lastElementChild);
  const feedback = document.createElement('output');
  feedback.setAttribute('aria-live','polite');
  body.append(row,feedback);
  tip(body,'开启后，通过 Wi-Fi 或 USB 网络连接的设备可访问原厂共享目录。访客可能拥有写入权限，请仅在可信网络中开启。');

  const access = block('连接共享文件夹','zte-smb-access');
  const addresses = access.querySelector('.advanced-content');
  const copied = document.createElement('output');
  copied.setAttribute('aria-live','polite');
  const entries = [
    ['Windows', host => '\\\\' + host, '在文件资源管理器地址栏粘贴并回车。'],
    ['macOS / iOS', host => 'smb://' + host, 'Mac 在访达按 ⌘K，iPhone 或 iPad 在「文件」中选择「连接服务器」。'],
    ['Android', host => host, '在支持 SMB 的文件管理器中添加局域网服务器，填写此地址。'],
  ].map(([name,format,help]) => {
    const container = document.createElement('div');
    const title = document.createElement('h3');
    title.textContent = name;
    const value = document.createElement('code');
    value.textContent = '正在获取地址';
    const copy = actionButton('复制地址');
    copy.setAttribute('aria-label','复制 ' + name + ' 地址');
    copy.disabled = true;
    copy.addEventListener('click',async () => {
      try {
        await copyConsoleText(value.textContent,container);
        setText(copied,name + ' 地址已复制');
      } catch (error) { setText(copied,error.message); }
    });
    container.append(title,value,copy);
    tip(container,help);
    addresses.append(container);
    return host => {
      setText(value,host ? format(host) : '未获取到局域网地址');
      copy.disabled = !host;
    };
  });
  addresses.append(copied);
  let saving = false;
  const show = data => {
    toggle.checked = data.enabled;
    toggle.disabled = false;
    status.dataset.state = !data.listenerKnown ? 'unknown' :
      data.enabled !== data.listening ? 'warning' : data.listening ? 'running' : 'off';
    setText(status,!data.listenerKnown ? (data.enabled ? '已开启' : '已关闭') + ' · 监听状态未知' :
      data.enabled ? (data.listening ? '运行中 · 445' : '已开启 · 未监听') :
      (data.listening ? '已关闭 · 仍在监听' : '已关闭'));
    entries.forEach(update => update(data.host));
  };
  const refresh = readCard(card,'zte-file-sharing',data => {
    if (!saving) {
      show(data);
      if (!feedback.firstElementChild) setText(feedback,'');
    }
  },feedback);
  toggle.addEventListener('change',async () => {
    const enabled = toggle.checked;
    toggle.checked = !enabled;
    saving = toggle.disabled = true;
    try {
      const message = enabled ? '开启原厂文件共享？连接到设备的访客可能可以读取、修改或删除共享文件。' :
        '关闭原厂文件共享？正在使用 SMB 的设备可能会断开连接。';
      if (!await confirmAction(message)) return;
      showSaveResult(feedback,'pending');
      const data = await (await post('zte-file-sharing',{action:'save',enabled,confirmed:true})).json();
      show(data);
      showSaveResult(feedback,'success','已核对原厂开关');
    } catch (error) {
      showSaveResult(feedback,'error',error);
    } finally {
      saving = toggle.disabled = false;
      setTimeout(() => { if (card.isConnected) void refresh(); },1500);
    }
  });
  return [card,access];
}

function mountExtensions(root) {
  const tabs = document.createElement('div');
  tabs.className = 'segmented zte-service-tabs';
  tabs.setAttribute('role', 'group');
  tabs.setAttribute('aria-label', '扩展功能');
  root.append(tabs);
  const sections = [
    {view:'', label:'Tailscale', mount:mountTailscale},
    {view:'openlist', label:'OpenList', mount:node => node.append(...openListPanels())},
  ];
  for (const section of sections) {
    const button = actionButton(section.label);
    button.className = 'segment';
    button.dataset.module = 'zte-extensions';
    button.dataset.view = section.view;
    const node = document.createElement('div');
    node.className = 'zte-extension-panel';
    node.id = 'zte-extension-' + (section.view || 'tailscale');
    button.setAttribute('aria-controls', node.id);
    tabs.append(button);
    root.append(node);
    Object.assign(section, {button, node});
  }
  // Keep each editor mounted across tab changes. Hidden panels are skipped by
  // refreshPageData and canPoll, so switching never changes a service's state.
  root.selectExtension = view => {
    if (root.dataset.view === view) return;
    root.dataset.view = view;
    for (const {button,node,mount,view:key} of sections) {
      const active = key === view;
      button.setAttribute('aria-pressed', String(active));
      node.hidden = !active;
      if (active && !node.hasChildNodes()) mount(node);
    }
  };
}

function openListPanels() {
  const service = block('OpenList 服务', 'openlist-service');
  service.classList.add('zte-openlist-service');
  const status = document.createElement('p');
  status.setAttribute('aria-live', 'polite');
  status.textContent = '正在读取 OpenList 状态';
  const feedback = document.createElement('output');
  feedback.setAttribute('aria-live', 'polite');
  const start = actionButton('启动');
  const stop = actionButton('停止');
  const autoStart = document.createElement('input');
  autoStart.type = 'checkbox';
  const startup = switchRow('开机自启', autoStart);
  startup.classList.add('zte-tail-autostart');
  const actions = document.createElement('div');
  actions.className = 'zte-openlist-actions';
  actions.append(start, stop);
  const open = document.createElement('a');
  open.className = 'button quiet';
  open.textContent = '打开页面';
  open.setAttribute('aria-label', '打开 OpenList');
  open.target = '_blank';
  open.rel = 'noopener noreferrer';
  open.hidden = true;
  const credentials = actionButton('登录凭据');
  const links = document.createElement('div');
  links.className = 'zte-openlist-actions';
  links.append(open, credentials);
  const logout = actionButton('退出登录');
  const resetLogin = actionButton('重置登录');
  const loginActions = document.createElement('div');
  loginActions.className = 'zte-openlist-actions';
  loginActions.append(logout, resetLogin);
  const account = document.createElement('p');
  account.className = 'field-note';
  account.setAttribute('aria-live', 'polite');
  account.hidden = true;
  const summary = workspaceSummary('运行状态', status, account, startup);
  summary.classList.add('zte-openlist-status');
  const controls = document.createElement('div');
  controls.className = 'zte-openlist-controls';
  controls.append(actions, links, loginActions);
  const content = service.querySelector('.advanced-content');
  content.append(summary, controls, feedback);

  const form = document.createElement('form');
  form.className = 'advanced-fields';
  const port = document.createElement('input');
  port.type = 'number';
  port.min = '1024';
  port.max = '65535';
  port.required = true;
  const save = actionButton('保存设置');
  save.type = 'submit';
  form.append(field('HTTP 端口', port), save);
  const configuration = workspaceSection('监听设置', form);
  configuration.dataset.monitorRows = 'openlist-config';
  const updateButton = actionButton('检查更新');
  const version = document.createElement('p');
  const progress = document.createElement('output');
  progress.setAttribute('aria-live', 'polite');
  const updates = workspaceSection('核心在线更新', version, updateButton, progress);
  updates.dataset.monitorRows = 'openlist-update';
  const settings = document.createElement('div');
  settings.className = 'zte-openlist-cards';
  for (const card of [configuration, updates]) card.classList.add('panel', 'advanced-panel', 'zte-module-panel');
  settings.append(configuration, updates);

  let data;
  let busy = false;
  let timer;
  let requestID = 0;
  const sync = () => {
    setText(start, data?.running ? '已启动' : data?.processActive ? '启动中…' : '启动');
    start.classList.toggle('zte-connected', data?.running === true);
    start.disabled = busy || !data || !!data.processActive || data.powerSaving === true;
    stop.disabled = busy || !data?.processActive;
    port.disabled = save.disabled = credentials.disabled = busy || !data;
    logout.disabled = resetLogin.disabled = busy || !data?.canManageLogin;
    autoStart.disabled = busy || !data;
    updateButton.disabled = busy || !data || !!data.update?.running;
  };
  const readStatus = registerRefresh(service, () => update(), () => update('', {}, true));
  function poll() {
    clearTimeout(timer);
    if (!canPoll(service, poll)) return;
    timer = setTimeout(() => {
      if (!canPoll(service, poll)) return;
      if (busy) poll();
      else void readStatus(true);
    }, data?.update?.running ? 1600 : 5000);
  }
  async function update(action = '', values = {}, background = false) {
    if (busy) return;
    const id = ++requestID;
    const operation = {settings:'保存',logout:'退出登录','reset-login':'重置登录'}[action];
    if (action) {
      busy = true;
      if (operation) showSaveResult(feedback, 'pending', '', operation);
      else setText(feedback, '');
      sync();
    }
    try {
      const next = await (await post('openlist', {action,...values, ...(background ? {statusOnly:true} : {})}, values.confirmed ? 42000 : 18000)).json();
      if (id !== requestID || !service.isConnected) return false;
      if (action === 'credentials') {
        account.textContent = '账号 ' + next.username + ' · 控制台发放密码 ' + next.initialPassword;
        account.hidden = false;
        return;
      }
      if (!background) {
        syncValue(port, next.port, action === 'settings');
        syncValue(autoStart, next.autoStart, action === 'autostart');
      }
      data = {...data, ...next};
      setText(status, data.running ? 'OpenList 已启动 · 端口 ' + data.runningPort :
        data.processActive ? 'OpenList 进程运行中，网页暂未就绪' : data.powerSaving ? 'OpenList 因省电暂停' : 'OpenList 已停止');
      open.hidden = !data.running;
      if (data.running) {
        const address = new URL(location.href);
        address.protocol = 'http:';
        address.port = data.runningPort;
        address.pathname = '/';
        address.search = address.hash = '';
        if (open.href !== address.href) open.href = address.href;
      } else if (open.hasAttribute('href')) open.removeAttribute('href');
      setText(version, '已安装 v' + data.version + (data.runningVersion && data.runningVersion !== data.version ?
        ' · 运行中 v' + data.runningVersion : ''));
      setText(progress, data.update?.message || '更新来源 OpenList 官方稳定版');
      if (action === 'settings') showSaveResult(feedback, 'success', data.message ||
        (data.processActive && data.port !== data.runningPort ? '重新启动 OpenList 后应用新端口' : '端口已更新'));
      else if (operation) showSaveResult(feedback, 'success', data.message, operation);
      else if (data.message && (action || !background && !feedback.querySelector('.zte-save-result'))) setText(feedback, data.message);
    } catch (error) {
      if (id !== requestID) return;
      if (action === 'autostart') autoStart.checked = !!data?.autoStart;
      if (!data) status.textContent = 'OpenList 状态读取中';
      if (operation) showSaveResult(feedback, 'error', error, operation);
      else if (action || !background && !feedback.querySelector('.zte-save-result')) setText(feedback, error.message);
      return false;
    } finally {
      if (id === requestID) {
        busy = false;
        sync();
        poll();
      }
    }
  }
  start.addEventListener('click', () => void update('start'));
  stop.addEventListener('click', () => void update('stop'));
  autoStart.addEventListener('change', () => void update('autostart', {enabled:autoStart.checked}));
  updateButton.addEventListener('click', () => void update('update'));
  credentials.addEventListener('click', () => {
    if (!account.hidden) {
      account.textContent = '';
      account.hidden = true;
    } else void update('credentials');
  });
  for (const [button, action, message] of [
    [logout, 'logout', '退出 OpenList 的全部网页会话？运行中的 OpenList 会短暂重启。'],
    [resetLogin, 'reset-login', '重置 OpenList 管理员密码并退出全部网页会话？新密码可在「登录凭据」查看。运行中的 OpenList 会短暂重启。'],
  ]) {
    button.addEventListener('click', async () => {
      if (busy || !await confirmAction(message)) return;
      setText(account, '');
      account.hidden = true;
      void update(action, {confirmed:true});
    });
  }
  form.addEventListener('submit', event => {
    event.preventDefault();
    event.stopPropagation();
    void update('settings', {port:port.valueAsNumber});
  });
  sync();
  void readStatus();
  return [service, settings];
}

function dnsSettingsPanel() {
  const layout = document.createElement('div');
  layout.className = 'zte-network-dns-panels';
  const panels = {};
  for (const [key, title, label, placeholder, description] of [
    ['hotspot', '热点 DNS', '上游服务器', '例如 223.5.5.5, 2400:3200::1',
      '可填写 1 至 4 个 IPv4 或 IPv6 地址，用逗号或空格分隔。客户端仍使用热点网关作为 DNS，域名映射优先于上游查询。'],
    ['device', '本机 DNS', '私人 DNS 域名', '例如 dns.alidns.com',
      '自定义使用 Android 私人 DNS，请填写支持 DNS over TLS（端口 853）的服务商域名。设置作用于 U30 Air 本机应用。'],
  ]) {
    const card = block(title, 'dns-' + key);
    const content = card.querySelector('.advanced-content');
    const status = document.createElement('p');
    status.className = 'field-note';
    status.setAttribute('aria-live', 'polite');
    status.textContent = '正在读取 DNS 状态';
    const form = document.createElement('form');
    const fields = document.createElement('fieldset');
    fields.disabled = true;
    const mode = document.createElement('select');
    mode.add(new Option('系统默认', 'system'));
    mode.add(new Option('自定义', 'custom'));
    const input = document.createElement('input');
    input.placeholder = placeholder;
    input.autocomplete = 'off';
    input.autocapitalize = 'off';
    input.spellcheck = false;
    input.maxLength = 254;
    const custom = field(label, input);
    function syncMode() {
      custom.hidden = mode.value !== 'custom';
      input.required = !custom.hidden;
      syncPickers.get(mode)?.();
    }
    mode.addEventListener('change', syncMode);
    syncMode();
    const actions = document.createElement('div');
    actions.className = 'advanced-actions';
    const save = actionButton('保存设置');
    save.type = 'submit';
    save.disabled = true;
    const refresh = actionButton('刷新状态');
    const result = document.createElement('output');
    result.setAttribute('aria-live', 'polite');
    actions.append(save, refresh, result);
    fields.append(field('DNS 模式', themedSelect(mode, '请选择')), custom, actions);
    form.append(fields);
    content.append(status, form);
    tip(content, description);
    layout.append(card);

    let saving = false;
    function render(data, saved = false) {
      if (saving && !saved) return;
      if (data.error || (key === 'hotspot' && !data.available)) {
        status.textContent = data.error || '热点 DNS 状态读取中';
        save.disabled = true;
        return;
      }
      save.disabled = false;
      syncValue(mode, data.mode, saved);
      syncValue(input, key === 'hotspot' ? (data.servers || []).join(', ') : data.hostname, saved);
      syncMode();
      if (key === 'hotspot') {
        const gateway = data.gateway ? '客户端 DNS ' + data.gateway + ' · ' : '';
        const upstream = data.effective?.length ? '当前上游 ' + data.effective.join('、') : '正在等待上联网路';
        status.textContent = gateway + upstream + (data.mode === 'custom' && !data.applied ? ' · 已保存，待应用' : '');
      } else if (data.mode === 'custom') {
        status.textContent = data.validated ? '私人 DNS 已通过 Android 验证' :
          (data.connected ? '私人 DNS 尚未通过 Android 验证' : '等待网络连接');
      } else {
        const servers = data.servers?.length ? '当前网络 DNS ' + data.servers.join('、') : '正在等待网络连接';
        const security = data.validated ? ' · 私人 DNS 已启用' : data.privateMode === 'off' ? ' · 私人 DNS 关闭' : '';
        status.textContent = servers + security;
      }
    }

    async function update(values) {
      saving = fields.disabled = true;
      showSaveResult(result, 'pending');
      try {
        const data = await (await post('network/dns', values)).json();
        render(data[key], true);
        showSaveResult(result, 'success');
      } catch (error) {
        showSaveResult(result, 'error', error);
      } finally {
        saving = fields.disabled = false;
      }
    }
    refresh.addEventListener('click', () => void read());
    form.addEventListener('submit', event => {
      event.preventDefault();
      event.stopPropagation();
      const values = {action:key, mode:mode.value};
      if (key === 'hotspot') values.servers = input.value.trim().split(/[\s,，]+/).filter(Boolean);
      else values.hostname = input.value;
      void update(values);
    });
    panels[key] = {render, status, ready:() => { if (!saving) fields.disabled = false; }};
  }
  const read = registerRefresh(layout, async () => {
    try {
      const data = await (await post('network/dns')).json();
      if (layout.isConnected) {
        for (const [key, panel] of Object.entries(panels)) panel.render(data[key]);
      }
    } catch (error) {
      for (const panel of Object.values(panels)) setText(panel.status, error.message);
    } finally {
      for (const panel of Object.values(panels)) panel.ready();
    }
  });
  void read();
  return layout;
}

function firewallPanel() {
  const card = block('防火墙', 'kernel-firewall');
  const content = card.querySelector('.advanced-content');
  const form = document.createElement('form');
  const body = document.createElement('fieldset');
  body.disabled = true;
  const enable = document.createElement('input');
  enable.type = 'checkbox';
  const status = document.createElement('p');
  status.className = 'field-note';
  const groups = {};
  body.append(switchRow('启用防火墙规则', enable), status);

  const input = (type = 'text', placeholder = '') => {
    const node = document.createElement('input');
    node.type = type;
    node.placeholder = placeholder;
    if (type === 'number') {
      node.min = '1';
      node.max = '65535';
      node.step = '1';
    } else {
      node.autocomplete = 'off';
      node.spellcheck = false;
    }
    return node;
  };
  function group(key, title, hint, fields) {
    const section = document.createElement('section');
    const heading = document.createElement('h3');
    heading.textContent = title;
    const list = document.createElement('div');
    const add = actionButton('添加规则');
    const rows = [];
    let baseline;
    function append(record = {}) {
      const row = document.createElement('div');
      row.className = 'advanced-fields';
      const controls = {};
      for (const [name, label, type, placeholder] of fields) {
        let node;
        if (type === 'protocol') {
          node = document.createElement('select');
          node.append(new Option('TCP','tcp'),new Option('UDP','udp'));
          node.value = record[name] || 'tcp';
        } else {
          node = input(type,placeholder);
          node.value = record[name] ?? '';
        }
        controls[name] = node;
        row.append(field(label, type === 'protocol' ? themedSelect(node,'选择协议') : node));
      }
      const actions = document.createElement('div');
      actions.className = 'advanced-actions';
      const remove = actionButton('移除');
      const entry = {row, controls};
      remove.addEventListener('click', () => {
        row.remove();
        rows.splice(rows.indexOf(entry),1);
        add.disabled = false;
      });
      actions.append(remove);
      row.append(actions);
      list.append(row);
      rows.push(entry);
      add.disabled = rows.length >= 32;
    }
    add.addEventListener('click', () => append());
    section.append(heading,list,add);
    tip(section,hint);
    body.append(section);
    groups[key] = {
      render(records = [], force = false) {
        const values = JSON.stringify(this.values());
        if (!force && baseline !== undefined && baseline !== values) return;
        if (JSON.stringify(records) !== values) {
          while (rows.length > records.length) rows.pop().row.remove();
          records.forEach((item, index) => {
            const record = key === 'domains' ? {domain:item} : item;
            if (!rows[index]) append(record);
            else for (const [name, node] of Object.entries(rows[index].controls)) {
              syncValue(node, record[name] ?? (node.tagName === 'SELECT' ? 'tcp' : ''), true);
              syncPickers.get(node)?.();
            }
          });
        }
        baseline = JSON.stringify(this.values());
        add.disabled = rows.length >= 32;
      },
      values() {
        return rows.map(({controls}) => {
          const values = Object.fromEntries(Object.entries(controls).map(([key,node]) =>
            [key, node.type === 'number' ? Number(node.value) : node.value.trim()]));
          return key === 'domains' ? values.domain : values;
        });
      },
    };
  }

  group('ip','IP 地址过滤','拦截热点客户端的转发流量。支持 IPv4、IPv6 和 CIDR，留空表示不限。',[
    ['source','源地址','text','留空表示不限'],['destination','目的地址','text','留空表示不限'],
  ]);
  group('domains','域名过滤','过滤使用热点 DNS 的客户端查询。每条规则匹配一个完整域名，子域名需单独填写。',[
    ['domain','域名','text','example.com'],
  ]);
  group('ports','端口转发','来自蜂窝入口的 IPv4 TCP 或 UDP 流量转发至内网客户端。外部接入取决于运营商。',[
    ['protocol','协议','protocol'],['external','外部端口','number'],
    ['ip','内网 IPv4','text'],['internal','内网端口','number'],
  ]);
  const dmz = input('text','留空关闭');
  body.append(field('DMZ 主机 IPv4',dmz));
  tip(body,'DMZ 接收未匹配到转发规则的 TCP 和 UDP 流量。控制台、ADB 及其他保留端口继续留在本机。');
  const upnp = document.createElement('input');
  upnp.type = 'checkbox';
  const upnpStatus = document.createElement('p');
  upnpStatus.className = 'field-note';
  const upnpEntries = document.createElement('ul');
  body.append(switchRow('UPnP 自动映射',upnp), upnpStatus, upnpEntries);
  tip(body,'局域网客户端可以为自己的 IPv4 地址申请 TCP 或 UDP 映射。自动映射需要启用防火墙。');
  const actions = document.createElement('div');
  actions.className = 'advanced-actions';
  const save = actionButton('保存规则');
  save.type = 'submit';
  const refresh = actionButton('刷新状态');
  const feedback = document.createElement('output');
  feedback.setAttribute('aria-live','polite');
  actions.append(save,refresh,feedback);
  body.append(actions);
  form.append(body);
  content.append(form);

  const render = (data, saved) => {
    syncValue(enable, data.config.enabled, saved);
    for (const [key, rows] of Object.entries(groups)) rows.render(data.config[key] || [], saved);
    syncValue(dmz, data.config.dmz, saved);
    syncValue(upnp, data.config.upnp === true, saved);
    const mappings = data.upnp?.mappings || [];
    upnpStatus.textContent = data.upnp?.error || (data.upnp?.running ? 'UPnP 在线 · ' + mappings.length + ' 条映射'
      : upnp.checked && enable.checked ? '正在等待局域网服务' : 'UPnP 已关闭');
    syncList(upnpEntries, mappings, item => item.protocol + ':' + item.external,
      () => document.createElement('li'), (li, item) => {
      const expires = item.expires && !item.expires.startsWith('0001-') ? new Date(item.expires).toLocaleString() : '本次运行有效';
      setText(li, item.protocol.toUpperCase() + ' ' + item.external + ' → ' + item.ip + ':' + item.internal + ' · ' + expires +
        (item.description ? ' · ' + item.description : ''));
    });
    status.textContent = data.error || (data.config.enabled ? '自定义规则已启用' : '自定义规则已关闭') +
      (data.wanReady ? ' · 蜂窝 IPv4 就绪' : ' · 等待蜂窝 IPv4');
  };
  let saving = false, ready = false;
  async function update(values) {
    if (saving) return;
    const saved = !!values.action;
    if (saved || !ready) body.disabled = true;
    saving = saved;
    if (saved) showSaveResult(feedback, 'pending');
    try {
      const data = await (await post('network/firewall',values,29000)).json();
      if (!saving || saved) render(data, saved);
      ready = true;
      if (saved) showSaveResult(feedback, 'success', data.error || '规则已应用');
    } catch (error) {
      if (saved) showSaveResult(feedback, 'error', error);
      else if (!feedback.querySelector('.zte-save-result')) setText(feedback, error.message);
    }
    finally {
      if (saved) saving = false;
      if (!saving) body.disabled = false;
    }
  }
  const read = registerRefresh(card, () => update({}));
  refresh.addEventListener('click', read);
  form.addEventListener('submit', event => {
    event.preventDefault();
    event.stopPropagation();
    const config = Object.fromEntries(Object.entries(groups).map(([key,rows])=>[key,rows.values()]));
    void update({action:'save',config:{...config,enabled:enable.checked,upnp:upnp.checked,dmz:dmz.value.trim()}});
  });
  void read();
  return card;
}

function networkTuningPanel() {
  const card = block('网络增强', 'network-tuning');
  const content = card.querySelector('.advanced-content');
  const offload = document.createElement('dl');
  offload.className = 'zte-tuning-status';
  const statusItem = title => {
    const row = document.createElement('div');
    const label = document.createElement('dt');
    const value = document.createElement('dd');
    label.textContent = title;
    value.textContent = '读取中';
    row.append(label, value);
    offload.append(row);
    return value;
  };
  const bpf = statusItem('Android BPF 转发');
  const hardware = statusItem('Android 硬件卸载');
  const bpfSwitch = document.createElement('input');
  bpfSwitch.type = 'checkbox';
  bpfSwitch.disabled = true;
  bpfSwitch.setAttribute('role', 'switch');
  const bpfSettings = document.createElement('div');
  bpfSettings.hidden = true;
  const bpfHint = document.createElement('p');
  bpfHint.className = 'field-note';
  bpfHint.hidden = true;
  const bpfResult = document.createElement('output');
  bpfSettings.append(switchRow('开机启用 BPF', bpfSwitch), bpfHint, bpfResult);
  const form = document.createElement('form');
  const fields = document.createElement('fieldset');
  fields.className = 'advanced-fields';
  const algorithms = document.createElement('select');
  const ecn = document.createElement('select');
  for (const [value, label] of [[0, '关闭'], [1, '主动协商'], [2, '接受对端协商']]) ecn.add(new Option(label, value));
  const algorithmPicker = themedSelect(algorithms, '读取中');
  const ecnPicker = themedSelect(ecn, '读取中');
  const fastOpen = document.createElement('input');
  fastOpen.type = 'checkbox';
  const autoStart = document.createElement('input');
  autoStart.type = 'checkbox';
  const save = actionButton('应用');
  save.type = 'submit';
  const message = document.createElement('output');
  message.setAttribute('aria-live', 'polite');
  const options = document.createElement('div');
  options.className = 'zte-tuning-fields';
  options.append(field('TCP 拥塞算法', algorithmPicker), field('TCP ECN', ecnPicker),
    switchRow('TCP Fast Open 服务端', fastOpen), switchRow('开机自启', autoStart));
  const actions = document.createElement('div');
  actions.className = 'advanced-actions';
  actions.append(save, message);
  fields.append(options, actions);
  form.append(fields);
  content.append(offload, bpfSettings, form);
  tip(content, '开启开机自启后，设备启动时会重新应用已保存的设置。TCP 设置作用于本机新建的连接。');
  let current, updating = false;
  function display(data, saved) {
    current = data;
    syncOptions(algorithms, (data.algorithms || []).map(name => new Option(name.toUpperCase(), name)));
    syncValue(algorithms, data.congestion, saved);
    syncValue(ecn, data.ecn, saved);
    syncPickers.get(algorithms)?.();
    syncPickers.get(ecn)?.();
    algorithmPicker.querySelector('button').disabled = !algorithms.options.length;
    ecnPicker.querySelector('button').disabled = data.ecn === undefined;
    fastOpen.disabled = data.fastOpenServer === undefined;
    syncValue(fastOpen, data.fastOpenServer === true, saved);
    syncValue(autoStart, data.autoStart !== false, saved);
    save.disabled = !algorithms.options.length && data.ecn === undefined && fastOpen.disabled;
    setText(bpf, data.bpfOffload === true ? '已加载' : data.bpfOffload === false ? '未加载' : '读取中');
    setText(hardware, data.hardwareOffload === true ? '已启动' : data.hardwareOffload === false ? '未启动' : '读取中');
    bpfSettings.hidden = typeof data.bpfConfigured !== 'boolean';
    bpfSwitch.checked = data.bpfConfigured === true;
    const pending = !bpfSettings.hidden && typeof data.bpfOffload === 'boolean' && data.bpfConfigured !== data.bpfOffload;
    const detail = [pending ? '设置将在设备重启后加载' : '',
      data.repeaterActive ? '当前 Wi-Fi 中继使用独立软件转发，此开关用于 Android 原生热点' : ''].filter(Boolean).join('。');
    bpfHint.hidden = !detail;
    setText(bpfHint, detail);
  }
  async function update(values = {}) {
    if (updating) return;
    updating = true;
    bpfSwitch.disabled = true;
    const result = values.action === 'bpf' ? bpfResult : message;
    if (values.action || !current) fields.disabled = true;
    if (values.action) showSaveResult(result, 'pending');
    try {
      const data = await (await post('network/tuning', values)).json();
      display(data, values.action === 'apply');
      if (values.action === 'bpf') {
        showSaveResult(result, 'success', values.enabled ? '已设为开机启用 BPF' : '已关闭 BPF 开机启用');
      } else if (values.action === 'apply') {
        if (data.startupError) showSaveResult(message, 'error', '设置已应用，但' + data.startupError);
        else showSaveResult(message, 'success', data.autoStart ? '开机自启已开启' : '开机自启已关闭');
      } else if (!message.querySelector('.zte-save-result')) setText(message, data.startupError || '');
    } catch (err) {
      if (!current) {
        setText(bpf, '读取中');
        setText(hardware, '读取中');
      }
      if (values.action === 'bpf') bpfSwitch.checked = current?.bpfConfigured === true;
      if (values.action) showSaveResult(result, 'error', err);
      else if (!message.querySelector('.zte-save-result')) setText(message, err.message);
    } finally {
      updating = false;
      fields.disabled = !current;
      bpfSwitch.disabled = bpfSettings.hidden;
    }
  }
  form.addEventListener('submit', event => {
    event.preventDefault();
    event.stopPropagation();
    if (!current) return;
    const pending = {action:'apply',autoStart:autoStart.checked};
    if (algorithms.value) pending.congestion = algorithms.value;
    if (current.ecn !== undefined) pending.ecn = Number(ecn.value);
    if (current.fastOpenServer !== undefined) pending.fastOpenServer = fastOpen.checked;
    void update(pending);
  });
  bpfSwitch.addEventListener('change', () => void update({action:'bpf',enabled:bpfSwitch.checked}));
  void registerRefresh(card, () => update())();
  return card;
}

function mountVoLTE(page) {
  const content = page.querySelector('#advanced-mobile > .advanced-content');
  if (!password || !content || content.querySelector('#zte-volte')) return;
  const section = document.createElement('div');
  section.id = 'zte-volte';
  const toggle = document.createElement('input');
  toggle.type = 'checkbox';
  toggle.disabled = true;
  const row = switchRow('VoLTE', toggle);
  row.classList.add('setting-toggle');
  const status = document.createElement('output');
  status.className = 'field-note';
  status.setAttribute('aria-live', 'polite');
  status.textContent = '正在读取 VoLTE 状态';
  section.append(row, status);
  content.append(section);

  let state;
  let timer;
  let retries = 0;
  let refreshing = false;
  const retry = () => { if (canPoll(section, retry)) void refresh(); };
  async function refresh(enabled) {
    clearTimeout(timer);
    if (!section.isConnected || refreshing) return;
    refreshing = true;
    toggle.disabled = true;
    if (typeof enabled === 'boolean') {
      retries = 0;
    }
    try {
      state = await (await post('mobile/volte', enabled === undefined ? {} : {enabled})).json();
      toggle.checked = state.enabled;
      status.textContent = state.imsSMS === true ? 'IMS 短信可用' : state.enabled
        ? '已开启 · IMS 短信尚未就绪' : '已关闭 · 5G SA 下可能无法接收短信';
      if (state.enabled && state.imsSMS !== true && retries++ < 5) timer = setTimeout(retry, 4000);
    } catch (error) {
      toggle.checked = state?.enabled === true;
      status.textContent = error.message;
      if (!state && retries++ < 5) timer = setTimeout(retry, 4000);
    } finally {
      refreshing = false;
      toggle.disabled = !state;
    }
  }
  toggle.addEventListener('change', () => { void refresh(toggle.checked); });
  void registerRefresh(section, () => refresh())();
}

function mountZTERepeater(page) {
  const uplink = page.querySelector('#zte-wifi-uplink');
  if (!uplink || page.querySelector('#zte-wifi-repeater')) return;
  const card = block('Wi-Fi 中继', 'wifi-repeater');
  card.id = 'zte-wifi-repeater';
  card.hidden = true;
  const rows = card.querySelector('.advanced-content');
  const toggle = document.createElement('input');
  toggle.type = 'checkbox';
  toggle.setAttribute('role', 'switch');
  toggle.disabled = true;
  const autoStart = document.createElement('input');
  autoStart.type = 'checkbox';
  autoStart.setAttribute('role', 'switch');
  autoStart.disabled = true;
  const status = document.createElement('output');
  status.setAttribute('aria-live','polite');
  status.className = 'field-note';
  const ssid = document.createElement('strong');
  const chips = document.createElement('div');
  chips.className = 'zte-chip-row';
  const mode = document.createElement('select');
  mode.id = 'wifi-repeater-mode';
  mode.append(new Option('沿用热点', 'hotspot'), new Option('自定义', 'custom'));
  const modeField = field('配置方式', mode);
  const {passwordBox, passphrase, reveal, showPassword} = wifiPasswordField('wifi-repeater-password', '热点密码');
  passphrase.maxLength = 63;
  const save = actionButton('保存设置');
  const feedback = document.createElement('output');
  const customFields = document.createElement('div');
  customFields.className = 'zte-repeater-fields';
  const inputs = {};
  for (const [key, title, placeholder] of [
    ['ssid', '中继名称', '输入 Wi-Fi 名称'],
    ['gateway', '网关 / 前缀', '192.168.49.1/24'],
    ['dhcpStart', 'DHCP 起始地址', '192.168.49.50'],
    ['dhcpEnd', 'DHCP 结束地址', '192.168.49.149'],
    ['dns', 'IPv4 DNS', '留空沿用上联，以逗号分隔'],
  ]) {
    const input = document.createElement('input');
    input.id = 'wifi-repeater-' + key;
    input.placeholder = placeholder;
    input.autocomplete = 'off';
    if (key !== 'ssid') {
      input.spellcheck = false;
      input.autocapitalize = 'off';
    }
    inputs[key] = input;
    customFields.append(field(title, input));
  }
  const hint = document.createElement('p');
  hint.className = 'field-note';
  const actions = document.createElement('div');
  actions.className = 'zte-repeater-save';
  actions.append(save, hint);
  const info = workspaceSummary('运行状态', switchRow('启用中继', toggle), switchRow('开机自启', autoStart), ssid, chips, status);
  const config = workspaceSummary('', modeField, customFields, passwordBox, actions, feedback);
  config.classList.add('zte-repeater-details');
  rows.append(info, config);
  uplink.before(card);

  let busy = false;
  let state;
  let editing = false;
  let startupTimer;
  const editedFields = () => Object.fromEntries(Object.entries(inputs).map(([key, input]) => [key, input.value]));
  const isCustom = () => mode.value === 'custom';
  const hotspot = () => state.hotspot || {};
  const loadFields = () => {
    const profile = state.custom || {ssid:hotspot().ssid, passphrase:hotspot().passphrase, ...state.network};
    for (const [key, input] of Object.entries(inputs)) {
      if (input.value !== (profile[key] || '')) input.value = profile[key] || '';
    }
    const secret = (isCustom() ? profile.passphrase : hotspot().passphrase) || '';
    if (passphrase.value !== secret) {
      passphrase.value = secret;
      showPassword(false);
    }
  };
  const sync = () => {
    const canEdit = Boolean(state) && !busy;
    const upstream = page.zteUplinkState?.connected === true;
    const editablePassword = Boolean(state) && (isCustom() || hotspot().compatible === true);
    mode.disabled = !canEdit;
    const modeTrigger = modeField.querySelector('#choice-trigger-' + mode.id);
    if (modeTrigger) {
      modeTrigger.disabled = mode.disabled;
      modeTrigger.setAttribute('aria-label', '配置方式');
      const label = modeTrigger.querySelector('.select-value');
      if (label) setText(label, mode.selectedOptions[0]?.textContent);
    }
    toggle.disabled = busy || !state || (state.enabled !== true && (!upstream || !state.compatible));
    autoStart.disabled = !canEdit || (!state.autoStart && !state.compatible);
    customFields.hidden = !isCustom();
    for (const input of Object.values(inputs)) input.disabled = !canEdit;
    passwordBox.hidden = !editablePassword;
    passphrase.disabled = !canEdit || !editablePassword;
    reveal.disabled = !passphrase.value;
    save.disabled = !canEdit || !editing || (editablePassword && !passphrase.value);
    setText(passwordBox.querySelector('.field > span'), isCustom() ? '中继密码' : '热点密码');
    setText(hint, isCustom() ? '仅用于中继。DNS 留空时沿用上联，频段和信道跟随上联。' :
      '密码在下次从控制台开启普通热点时同步。');
  };
  page.syncZTERepeater = sync;
  const show = (data, submitted = false) => {
    state = page.zteRepeaterState = data;
    card.hidden = data.available === false;
    toggle.checked = data.enabled === true;
    autoStart.checked = data.autoStart === true;
    if (!editing || submitted) {
      editing = false;
      mode.value = data.mode || 'hotspot';
      loadFields();
    }
    setText(status, data.enabled ? data.pendingSync ? '中继已运行 · 新密码将在下次开启普通热点时同步' : '中继已运行'
      : data.autoStartWaiting ? data.error || '等待上联 Wi-Fi 就绪后启动'
      : data.error || (data.compatible ? '连接上联后可开启中继。' : '沿用模式需要热点启用 WPA2 或 WPA2/WPA3 混合加密。'));
    setText(ssid, data.enabled ? data.ssid || '' : '');
    ssid.hidden = !data.enabled;
    syncWiFiChips(chips, repeaterMeasurements(data));
    sync();
    page.syncZTERadioActions?.();
    clearTimeout(startupTimer);
    if (data.autoStartWaiting && card.isConnected) {
      startupTimer = setTimeout(() => { if (card.isConnected && !document.hidden) void read(); }, 5000);
    }
  };
  const read = readCard(card, 'wifi/repeater', data => { if (!busy) show(data); }, status);
  mode.addEventListener('change', () => {
    editing = true;
    loadFields();
    sync();
  });
  for (const input of [passphrase, ...Object.values(inputs)]) {
    input.addEventListener('input', () => { editing = true; sync(); });
  }
  autoStart.addEventListener('change', async () => {
    const enabled = autoStart.checked;
    busy = true;
    sync();
    showSaveResult(feedback, 'pending');
    try {
      show(await (await post('wifi/repeater', {action:'autostart', enabled})).json());
      showSaveResult(feedback, 'success', enabled ? '中继开机自启已开启' : '中继开机自启已关闭');
    } catch (error) {
      autoStart.checked = state?.autoStart === true;
      showSaveResult(feedback, 'error', error);
    } finally {
      busy = false;
      sync();
    }
  });
  toggle.addEventListener('change', async () => {
    busy = true;
    sync();
    let stopped = !toggle.checked;
    try {
      const data = await (await post('wifi/repeater', {action:stopped ? 'stop' : 'start'})).json();
      show(stopped ? {...state, ...data} : data);
    } catch (error) {
      stopped = false;
      toggle.checked = !toggle.checked;
      setText(status, error.message);
    } finally {
      busy = false;
      sync();
      if (stopped) void read();
    }
  });
  save.addEventListener('click', async () => {
    busy = true;
    sync();
    showSaveResult(feedback, 'pending');
    const fields = {action:'save', mode:mode.value};
    if (isCustom()) Object.assign(fields, editedFields(), {passphrase:passphrase.value});
    else if (hotspot().compatible) fields.passphrase = passphrase.value;
    try {
      show(await (await post('wifi/repeater', fields, 82000)).json(), true);
      showPassword(false);
      showSaveResult(feedback, 'success', state.mode === 'hotspot' && state.pendingSync ? '下次从控制台开启普通热点时同步' :
        state.enabled ? '中继已运行' : '');
    } catch (error) {
      showSaveResult(feedback, 'error', error);
    } finally {
      busy = false;
      sync();
    }
  });
}

function wifiPasswordField(id, label = 'Wi‑Fi 密码') {
  const passphrase = document.createElement('input');
  passphrase.id = id;
  passphrase.autocomplete = 'new-password';
  const passwordBox = document.createElement('div');
  passwordBox.className = 'password-field';
  const reveal = actionButton('');
  reveal.className = 'password-eye';
  reveal.setAttribute('aria-controls', id);
  const showPassword = visible => {
    passphrase.type = visible ? 'text' : 'password';
    reveal.setAttribute('aria-label', visible ? '隐藏 Wi-Fi 密码' : '显示 Wi-Fi 密码');
    reveal.setAttribute('aria-pressed', String(visible));
    reveal.innerHTML = glyph(visible ? 'eye-off' : 'eye');
  };
  reveal.addEventListener('click', () => showPassword(passphrase.type === 'password'));
  showPassword(false);
  passwordBox.append(field(label, passphrase), reveal);
  return {passwordBox, passphrase, reveal, showPassword};
}

function mountWifiUplink(page) {
  if (!page.querySelector('#wifi-password')) return;
  const existing = page.querySelector(':scope > #zte-wifi-uplink');
  if (existing) {
    if (page.lastElementChild !== existing) page.append(existing);
    return;
  }
  const card = block('Wi‑Fi 上联', 'wifi-uplink');
  card.id = 'zte-wifi-uplink';
  const rows = card.querySelector('[data-monitor-rows]');
  const toggle = document.createElement('input');
  toggle.type = 'checkbox';
  const stateText = document.createElement('p');
  stateText.className = 'field-note';
  const controls = document.createElement('form');
  controls.className = 'zte-uplink-controls';
  controls.hidden = true;
  const select = document.createElement('select');
  const picker = themedSelect(select, '选择已保存或可用网络');
  picker.querySelector('.select-value').textContent = '选择已保存或可用网络';
  const scan = actionButton('扫描网络');
  const connect = actionButton('连接');
  connect.type = 'submit';
  const {passwordBox, passphrase, reveal, showPassword} = wifiPasswordField('wifi-uplink-password');
  const actions = document.createElement('div');
  actions.className = 'zte-uplink-actions';
  actions.append(scan, connect);
  const feedback = document.createElement('output');
  feedback.setAttribute('aria-live', 'polite');
  rows.append(workspaceSummary('连接状态', switchRow('启用 Wi‑Fi 上联', toggle), stateText), controls, feedback);
  controls.append(field('上联网络', picker), passwordBox, actions);
  page.append(card);

  const securityName = {open:'开放', owe:'OWE', wpa2:'WPA2', wpa3:'WPA3'};
  let networks = [];
  let saved = [];
  let loadedSaved = false;
  let discovered = [];
  let state = {};
  if (zte) {
    try {
      const previous = JSON.parse(sessionStorage.getItem(uplinkStatusKey) || 'null');
      if (typeof previous?.enabled === 'boolean' && typeof previous.connected === 'boolean') state = previous;
    } catch {}
  }
  let credential;
  let editing = false;
  let busy = false;
  let checking = true;
  let currentStatus = false;
  let operation = '';
  const networkKey = network => network.id ? 'id:' + network.id : JSON.stringify([network.ssid, network.security || '']);
  const selected = () => networks.find(network => networkKey(network) === select.value);
  const matches = (first, other) => first.ssid === other.ssid && (first.security === other.security ||
    [first.security, other.security].every(mode => mode === 'wpa2' || mode === 'wpa3'));
  const connectedTo = (network, current = state) => current.connected === true && !!network && network.ssid === current.ssid &&
    (network.id && current.networkID ? network.id === current.networkID : !current.security || matches(network, current));
  const acceptStatus = (latest, keepLast = true) => {
    currentStatus = latest.available === false || typeof latest.connected === 'boolean';
    if (!currentStatus && keepLast && typeof state.connected === 'boolean') return;
    state = latest;
    if (!zte) return;
    try {
      if (!currentStatus || latest.available === false || typeof latest.enabled !== 'boolean') {
        sessionStorage.removeItem(uplinkStatusKey);
        return;
      }
      const snapshot = {};
      for (const key of ['enabled','connected','hotspotOn','switchHotspot','ssid','networkID','standard','frequency','rssi','linkSpeed','ip','security']) {
        const value = latest[key];
        if (typeof value === 'boolean' || typeof value === 'number' || typeof value === 'string') snapshot[key] = value;
      }
      sessionStorage.setItem(uplinkStatusKey, JSON.stringify(snapshot));
    } catch {}
  };
  const syncControls = () => {
    const network = selected();
    const mode = network?.security || (state.connected === true ? credential?.security || state.security : '');
    const needsPassword = mode === 'wpa2' || mode === 'wpa3';
    const enabled = state.enabled === true;
    const inactive = busy || checking || !currentStatus;
    const disconnecting = connectedTo(network);
    toggle.checked = enabled;
    toggle.disabled = inactive || state.available === false || (typeof state.enabled !== 'boolean' && state.hotspotOn !== false);
    controls.hidden = !enabled;
    scan.disabled = inactive;
    select.disabled = inactive || !select.options.length;
    syncPickers.get(select)?.();
    connect.disabled = inactive || !network || (!disconnecting && !network.id && !securityName[network.security]);
    const action = disconnecting ? '断开连接' : state.connected === true && network ? '切换网络' : '连接';
    setText(connect, operation || action);
    connect.dataset.actionTone = actionTone(action);
    passwordBox.hidden = !needsPassword;
    passphrase.required = needsPassword && !network?.id && !disconnecting;
    passphrase.placeholder = network?.id ? '留空使用已保存密码' : '';
    passphrase.disabled = inactive;
    reveal.disabled = inactive || !passphrase.value;
    let message;
    if (state.available === false) {
      message = state.unavailableReason || '当前固件未提供 Wi-Fi 上联';
    } else if (state.connected === true) {
      message = [currentStatus ? (enabled ? '已连接' : '仍连接') : '上次已连接', state.ssid,
        ...uplinkMeasurements(state).map(([,value]) => value)].filter(Boolean).join(' · ');
    } else if (state.hotspotOn === true) {
      message = state.switchHotspot ? '开启上联会先关闭普通热点。建议通过 USB 网络操作，连接上联后可开启中继。' :
        '请通过 USB 网络打开控制台，关闭热点后再开启上联。';
    } else if (typeof state.enabled === 'boolean') {
      const mode = enabled ? '已开启' : '已关闭';
      const connection = state.connected === false ? (currentStatus ? '未连接' : '上次未连接') : '';
      message = [mode, connection].filter(Boolean).join(' · ');
    } else {
      message = '';
    }
    const detail = currentStatus ? '' : checking ? '正在核对连接' : '暂未读取到当前状态';
    setText(stateText, [message, detail].filter(Boolean).join(' · '));
    if (zte) {
      page.zteUplinkState = currentStatus ? state : {};
      page.syncZTERepeater?.();
      page.syncZTERadioActions?.();
    }
  };
  const request = async fields => (await post('wifi/uplink', fields)).json();
  const loadCredentials = async () => {
    if (!zte || state.connected !== true) {
      credential = undefined;
      return;
    }
    const ssid = state.ssid;
    const networkID = state.networkID;
    if (credential?.ssid === ssid && credential.networkID === networkID) return;
    const data = await request({action:'credentials'});
    if (!card.isConnected || state.connected !== true || state.ssid !== ssid || state.networkID !== networkID) return;
    credential = data.ssid === state.ssid ? {...data, networkID} : undefined;
    if (!editing && credential && (!selected() || selected().ssid === credential.ssid) && passphrase.value !== (credential.passphrase || '')) {
      passphrase.value = credential.passphrase || '';
      showPassword(false);
    }
  };
  const setNetworks = (result, preferCurrent = false) => {
    const previous = selected();
    const active = state.connected === true && state.ssid ? result.find(network => connectedTo(network)) : undefined;
    let current = active;
    if (!current && state.connected === true && state.ssid) {
      current = {ssid:state.ssid, id:state.networkID, security:state.security || credential?.security,
        frequency:state.frequency, rssi:state.rssi};
      result = [current, ...result];
    }
    networks = result;
    const keep = previous && (networks.find(network => networkKey(network) === networkKey(previous)) ||
      networks.find(network => matches(network, previous)));
    const next = (preferCurrent ? current : keep) || keep || current;
    syncOptions(select, networks.map(network => {
      const details = [currentStatus && network === current ? '已连接' : '',
        network.id && saved.some(item => item.id === network.id) ? '已保存' : '', securityName[network.security],
        wifiBand(network.frequency), number(network.rssi, ' dBm')].filter(Boolean);
      return new Option([network.ssid, ...details].join(' · '), networkKey(network));
    }));
    select.value = next ? networkKey(next) : '';
    if (!editing || keep !== next) {
      passphrase.value = connectedTo(next) && next.ssid === credential?.ssid ? credential.passphrase || '' : '';
      editing = false;
      showPassword(false);
    }
    syncPickers.get(select)?.();
  };
  const mergeNetworks = (preferCurrent = false) => {
    setNetworks([...saved.map(network => ({...discovered.find(item => matches(network, item)), ...network})),
      ...discovered.filter(network => !saved.some(item => matches(item, network)))], preferCurrent);
  };
  const loadSaved = async () => {
    if (state.enabled === true && state.savedNetworks === false) loadedSaved = true;
    if (state.savedNetworks === true && state.enabled === true) {
      const data = await request({action:'saved'});
      saved = data.saved || [];
      loadedSaved = true;
    }
  };
  const run = async (message, action, label = '') => {
    busy = true;
    operation = label;
    feedback.textContent = message;
    syncControls();
    try {
      await action();
    } catch (error) {
      feedback.textContent = error.message;
    } finally {
      busy = false;
      operation = '';
      syncControls();
    }
  };
  const scanNetworks = async () => {
    const result = await request({ action:'scan' });
    discovered = (result.networks || []).filter(network => securityName[network.security]);
    mergeNetworks();
    feedback.textContent = discovered.length ? '找到 ' + discovered.length + ' 个可用网络' : '未发现新网络，可选择已保存网络';
  };
  toggle.addEventListener('change', async () => {
    const enabled = toggle.checked;
    const switchHotspot = enabled && state.hotspotOn === true && state.switchHotspot === true;
    if (switchHotspot && !await confirmAction('开启上联会断开普通热点上的设备。请确认已通过 USB 网络访问控制台。')) {
      syncControls();
      return;
    }
    run(enabled ? '正在开启上联' : '正在关闭上联', async () => {
      acceptStatus(await request({action:'toggle', enabled, switchHotspot}), false);
      credential = undefined;
      saved = [];
      loadedSaved = false;
      discovered = [];
      editing = false;
      setNetworks([]);
      feedback.textContent = '';
      if (zte) refreshPageData(page);
      if (enabled) {
        await loadCredentials();
        await loadSaved();
        mergeNetworks(true);
        syncControls();
        if (!saved.length) {
          feedback.textContent = '正在扫描网络';
          await scanNetworks();
        }
      }
    });
  });
  select.addEventListener('change', () => {
    editing = false;
    const network = selected();
    passphrase.value = connectedTo(network) && network.ssid === credential?.ssid ? credential.passphrase || '' : '';
    showPassword(false);
    syncControls();
  });
  passphrase.addEventListener('input', () => {
    editing = true;
    reveal.disabled = !passphrase.value;
  });
  scan.addEventListener('click', () => run('正在扫描网络', scanNetworks));
  const waitForLink = async (confirmed, latest) => {
    for (let attempt = 0; attempt < 12 && card.isConnected; attempt++) {
      if (typeof latest?.connected !== 'boolean') latest = await request({refresh:true});
      acceptStatus(latest);
      mergeNetworks();
      syncControls();
      if (currentStatus && confirmed(state)) return true;
      latest = undefined;
      await new Promise(resolve => setTimeout(resolve, 1250));
    }
    return false;
  };
  controls.addEventListener('submit', event => {
    event.preventDefault();
    const network = selected();
    if (busy || checking || !currentStatus || !network) return;
    if (connectedTo(network)) {
      const {ssid, networkID} = state;
      run('正在断开 ' + ssid, async () => {
        const latest = await request({action:'disconnect', ssid, networkID});
        const disconnected = await waitForLink(current => current.connected === false ||
          current.connected === true && !connectedTo({ssid, id:networkID, security:network.security}, current), latest);
        setText(feedback, disconnected ? (state.connected ? '已断开 · 当前连接 ' + state.ssid : '已断开连接') : '设备尚未确认断开，请刷新后再试');
        if (disconnected) refreshPageData(page);
      }, '断开中');
      return;
    }
    if (!network.id && !securityName[network.security]) return;
    const password = passphrase.value;
    const connection = network.id && (!editing || !password) ? {networkID:network.id} :
      {ssid:network.ssid, security:network.security, passphrase:password};
    passphrase.value = '';
    const target = connection.networkID ? network : {ssid:network.ssid, security:network.security};
    run('正在连接 ' + network.ssid, async () => {
      const latest = await request({action:'connect', ...connection});
      if (await waitForLink(current => connectedTo(target, current), latest)) {
        editing = false;
        await loadCredentials();
        await loadSaved();
        mergeNetworks(true);
        setText(feedback, '已连接');
        refreshPageData(page);
      } else {
        setText(feedback, '暂未连接到所选网络，请检查信号和密码');
      }
    }, '连接中');
  });
  const networkIdentity = current => JSON.stringify([
    current.enabled, current.connected, current.networkID, current.ssid, current.security,
  ]);
  let listedIdentity;
  async function refreshUplink(background) {
    if (busy || !card.isConnected) return false;
    const before = networkIdentity(state);
    if (!background) checking = !currentStatus;
    try {
      const latest = await request({refresh:true});
      if (!card.isConnected || busy) return false;
      if (background && latest.available !== false && typeof latest.connected !== 'boolean') return false;
      const current = selected();
      const followCurrent = !editing && (!current || connectedTo(current));
      acceptStatus(latest);
      const identity = networkIdentity(state);
      const shouldReload = !background || identity !== listedIdentity || !loadedSaved && state.enabled === true;
      if (currentStatus && shouldReload && !editing && !refreshBlocked(card)) {
        if (before !== identity || !background) credential = undefined;
        await loadCredentials();
        if (!card.isConnected || busy) return false;
        if (!loadedSaved || !background) await loadSaved();
        if (!card.isConnected || busy) return false;
        if (!refreshBlocked(card)) {
          mergeNetworks(followCurrent);
          listedIdentity = identity;
        }
      }
      return currentStatus;
    } catch (error) {
      if (card.isConnected && !busy && !background) setText(feedback, error.message);
      return false;
    } finally {
      checking = false;
      if (card.isConnected && !busy) syncControls();
    }
  }
  const refresh = registerRefresh(card, () => refreshUplink(false), () => refreshUplink(true));
  syncControls();
  void refresh();
  if (zte) {
    const update = async () => {
      if (!password || !canPoll(card, update)) return;
      if (busy) {
        setTimeout(update, 15000);
        return;
      }
      try { await refresh(true); }
      finally { if (password && canPoll(card, update)) setTimeout(update, 15000); }
    };
    setTimeout(update, 15000);
  }

}

function percentInput() {
  const input = document.createElement('input');
  input.type = 'number';
  input.min = 1;
  input.max = 100;
  input.step = 1;
  input.required = true;
  return input;
}

function showCharging(output, data) {
  const { error, state, supported, policy, barkReady, noticeError } = data;
  const warning = policy.enabled && policy.notify && !barkReady ? '请在转发设置中配置 Bark 地址' : '';
  const message = [supported ? (error || state) : '当前固件未提供兼容的充电开关', noticeError || warning]
    .filter(Boolean).join(' · ');
  if (output.textContent !== message) output.textContent = message;
}

function powerSavingSettings() {
  const card = block('省电模式', 'power-saving');
  card.dataset.powerSavingCard = '';
  const content = card.querySelector('.advanced-content');
  const toggle = document.createElement('input');
  toggle.type = 'checkbox';
  toggle.setAttribute('role', 'switch');
  toggle.disabled = true;
  const system = document.createElement('input');
  system.type = 'checkbox';
  system.setAttribute('role', 'switch');
  system.disabled = true;
  const pause = document.createElement('input');
  pause.type = 'checkbox';
  pause.setAttribute('role', 'switch');
  pause.disabled = true;
  const appNames = {
    'com.sprd.logmanager': '展锐日志管理',
    'com.sprd.validationtools': '展锐验证工具',
    'com.sprd.engineermode': '展锐工程模式',
  };
  const choices = new Map();
  const appOptions = document.createElement('div');
  appOptions.className = 'zte-power-apps';
  for (const [pkg, name] of Object.entries(appNames)) {
    const input = document.createElement('input');
    input.type = 'checkbox';
    input.setAttribute('role', 'switch');
    input.disabled = true;
    choices.set(pkg, input);
    appOptions.append(switchRow('限制' + name + '后台', input));
  }
  const status = document.createElement('p');
  status.className = 'field-note';
  status.setAttribute('aria-live', 'polite');
  const result = document.createElement('p');
  result.className = 'field-note';
  content.append(switchRow('启用省电模式', toggle), status, switchRow('Android 系统省电', system),
    switchRow('空闲时暂停本模块 OpenList', pause), appOptions, result);
  tip(content, '省电期间熄灭常规指示灯，保留低电量和高温警示。');
  tip(content, 'Wi-Fi 关闭后的后台扫描会暂停。单独开启 Android 系统省电时，Android 会应用自身的后台应用限制。');
  let saving = false, current;
  const controls = [toggle, system, pause, ...choices.values()];
  const disable = value => controls.forEach(input => { input.disabled = value; });
  const apply = data => {
    current = data;
    toggle.checked = data.enabled === true;
    system.checked = data.system === true;
    pause.checked = data.openList === true;
    for (const [pkg, input] of choices) input.checked = (data.apps || []).includes(pkg);
    powerSavingActive = data.active === true;
    disable(false);
    setText(status, data.enabled ? (data.active ? '电池供电 · 省电中' :
      (data.externalPower ? '外部供电 · 暂停省电' : '等待确认电池供电')) : '省电模式已关闭');
    const appStates = Object.entries(data.appStates || {}).map(([pkg, restricted]) => appNames[pkg] + (restricted ? '后台已限制' : '后台未受限'));
    setText(result, [
      data.active && (data.wifiScanState === '0' || data.wifiScanState === 'null') ? 'Wi-Fi 后台扫描已关闭' : '',
      data.system && data.systemState === '1' ? 'Android 系统省电已开启' :
        data.system && data.active ? '等待 Android 确认系统省电' : '',
      data.openListState === 'busy' ? 'OpenList 有连接，暂缓暂停' : data.openListState === 'paused' ? 'OpenList 已暂停' :
        data.openListState === 'stopped' ? '本模块的 OpenList 未运行' : '',
      ...appStates,
      data.error,
      data.active ? data.lightsError : '',
    ].filter(Boolean).join(' · '));
  };
  const refresh = readCard(card, 'battery/power-saving', data => { if (!saving) apply(data); }, status);
  card.refreshPowerSaving = () => { if (!saving) void refresh(); };
  card.applyPowerSaving = data => { if (!saving) apply(data); };
  async function save() {
    const apps = [...choices].filter(([, input]) => input.checked).map(([pkg]) => pkg);
    saving = true;
    disable(true);
    try {
      apply(await (await post('battery/power-saving', {enabled:toggle.checked, system:system.checked, openList:pause.checked, apps})).json());
    } catch (error) {
      if (current) apply(current);
      setText(status, error.message);
    } finally {
      saving = false;
      disable(false);
    }
  }
  for (const control of controls) control.addEventListener('change', save);
  return card;
}

function chargeSettings() {
  const card = block('电池充电管理', 'charge-settings');
  card.id = 'zte-charge-settings';
  const section = card.querySelector('[data-monitor-rows]');
  const form = document.createElement('form');
  const enabled = document.createElement('input');
  const notify = document.createElement('input');
  const factory = document.createElement('input');
  const direct = document.createElement('input');
  enabled.type = notify.type = factory.type = direct.type = 'checkbox';
  const resume = percentInput();
  const stop = percentInput();
  const fields = document.createElement('div');
  fields.className = 'advanced-fields';
  fields.append(field('降至此电量恢复充电（%）', resume), field('达到此电量暂停充电（%）', stop));
  const save = actionButton('保存设置');
  save.type = 'submit';
  const state = document.createElement('output');
  state.className = 'charge-state';
  state.setAttribute('aria-live', 'polite');
  const feedback = document.createElement('output');
  feedback.setAttribute('aria-live', 'polite');
  const controls = document.createElement('fieldset');
  controls.disabled = true;
  controls.className = 'charge-controls';
  const mainSwitch = switchRow('启用充电管理', enabled);
  const notice = switchRow('充电状态 Bark 通知', notify);
  const factorySwitch = switchRow('同步原厂插电保护区间', factory);
  const factoryStatus = document.createElement('output');
  factoryStatus.className = 'field-note';
  factoryStatus.setAttribute('aria-live', 'polite');
  const directRow = switchRow('外部电源优先', direct);
  const directStatus = document.createElement('p');
  directStatus.className = 'field-note';
  controls.append(mainSwitch, fields);
  if (zte) controls.append(directRow, directStatus);
  if (zte) controls.append(factorySwitch, factoryStatus);
  controls.append(notice, save);
  form.append(state, controls, feedback);
  section.append(form);
  let factorySupported = false, directSupported = false;
  const apply = (data, saved = false) => {
    showCharging(state, data);
    syncValue(enabled, data.policy.enabled, saved);
    syncValue(notify, data.policy.notify, saved);
    notify.disabled = !enabled.checked;
    syncValue(resume, data.policy.resume, saved);
    syncValue(stop, data.policy.stop, saved);
    directSupported = data.directPowerSupported === true;
    syncValue(direct, data.policy.directPower ?? false, saved);
    direct.disabled = !enabled.checked || !directSupported;
    const reserve = data.policy.resume;
    const enter = data.pauseLevel;
    setText(directStatus, directSupported ? [
      !data.policy.enabled ? '充电管理已关闭' : data.policy.directPower ? '外部电源优先已开启' : '外部电源优先已关闭',
      data.inputOnline ? (data.paused ? '外部电源已接入，驱动已暂停充电' : '外部电源已接入') : '等待外部电源',
      Number.isFinite(data.batteryMA) ? '电池电流 ' + data.batteryMA + ' mA' : '',
      data.policy.enabled ? '当前策略：达到 ' + enter + '% 暂停充电，降至 ' + reserve + '% 恢复。' : '',
    ].filter(Boolean).join(' · ') : '当前设备未报告可验证的独立供电路径');
    factorySupported = !!data.factoryRange;
    syncValue(factory, data.policy.syncFactory ?? false, saved);
    factory.disabled = !enabled.checked || !factorySupported;
    const range = data.factoryRange;
    setText(factoryStatus, data.factoryError || (range ? `原厂当前区间 ${range.resume}%–${range.stop}%` : '原厂充电区间暂不可调'));
    controls.disabled = !data.supported;
  };
  enabled.addEventListener('change', () => {
    notify.disabled = !enabled.checked;
    direct.disabled = !enabled.checked || !directSupported;
    factory.disabled = !enabled.checked || !factorySupported;
  });
  let saving = false;
  const refresh = readCard(card, 'battery/charging', data => { if (!saving) apply(data); }, feedback);
  form.addEventListener('submit', async event => {
    event.preventDefault();
    saving = true;
    const policy = { enabled: enabled.checked, notify: notify.checked, resume: resume.valueAsNumber, stop: stop.valueAsNumber };
    if (zte) { policy.syncFactory = factory.checked; policy.directPower = direct.checked; }
    controls.disabled = true;
    showSaveResult(feedback, 'pending');
    try {
      apply(await (await post('battery/charging', policy)).json(), true);
      showSaveResult(feedback, 'success');
      if (zte) setTimeout(() => { if (card.isConnected) void refresh(); }, 800);
    } catch (error) {
      controls.disabled = false;
      showSaveResult(feedback, 'error', error);
    } finally { saving = false; }
  });
  return card;
}

function indicatorSchemePanel(preview, network) {
  const card = block('指示灯方案', 'indicator-scheme');
  const section = card.querySelector('[data-monitor-rows]');
  const control = document.createElement('input');
  control.type = 'checkbox';
  control.disabled = true;
  const status = document.createElement('output');
  status.className = 'field-note';
  status.setAttribute('aria-live', 'polite');
  status.textContent = '正在读取方案';
  const battery = actionButton('温度设置');
  battery.dataset.jump = 'battery';
  const actions = document.createElement('div');
  actions.className = 'advanced-actions';
  actions.append(battery);
  section.append(switchRow('应用自定义方案', control), status);
  tip(section, '关闭后恢复原厂灯光。已保存的热点、蜂窝和温度规则会保留，重新开启即可应用。');
  section.append(actions);
  let current;
  function apply(data, refreshPreview = false) {
    current = data;
    control.checked = data.custom;
    control.disabled = !data.supported;
    preview.hidden = !data.custom;
    status.textContent = !data.supported ? '未检测到可配置的指示灯' :
      data.fault || (data.custom ? '自定义方案已开启' : '使用原厂灯光');
    showNetworkIndicators(network.querySelector('[data-network-indicator-status]'), data.network);
    if (refreshPreview && data.custom) void dataRefreshers.get(preview)?.();
  }
  post('indicators/scheme').then(response => response.json()).then(data => apply(data)).catch(error => {
    status.textContent = error.message;
  });
  control.addEventListener('change', async () => {
    control.disabled = true;
    status.textContent = control.checked ? '正在应用方案' : '正在恢复原厂灯光';
    try {
      apply(await (await post('indicators/scheme', {custom:control.checked})).json(), true);
    } catch (error) {
      apply(current);
      status.textContent = error.message;
    }
  });
  return card;
}

function showNetworkIndicators(output, data) {
  if (Number(output.dataset.sampledAt || 0) > data.sampledAt) return;
  output.dataset.sampledAt = data.sampledAt;
  let text = '未检测到兼容的网络指示灯';
  if (data.supported && data.factory) {
    text = data.fault || '原厂控制 · 已保存的设置将在开启自定义方案后应用';
  } else if (data.supported) {
    const wifiColor = data.colors?.wifi || '白';
    const radioColor = data.colors?.cellular || '白';
    const wifiMode = data.policy.wifiMode;
    const cellAlternates = zte && data.policy.cellMode === 'alternate';
    const wifiBehavior = wifiMode === 'alternate-blink' || wifiMode === 'client-steady' ?
      (data.clients > 0 ? (wifiMode === 'client-steady' ? '蓝灯常亮' : '蓝白交替闪烁') : '白灯常亮') :
      wifiColor + '灯' + (data.clients > 0 && wifiMode === 'blink' ? '闪烁' : '常亮');
    const wifi = !data.policy.wifi ? 'Wi‑Fi 由原厂控制' : zte
      ? data.wifiOnline && !data.wifiRepeater ? 'Wi‑Fi 上联已联网 · ' + data.uplinkColor + '灯常亮'
        : data.hotspotOn === false ? '热点关闭 · Wi‑Fi 灯熄灭' : data.hotspotOn !== true ? '热点状态读取中'
        : [data.wifiRepeater ? '中继已开启' : '热点已开启', data.clients >= 0 ? data.clients + ' 台已接入' : '接入数读取中', wifiBehavior].join(' · ')
      : data.clients > 0 ? data.clients + ' 台已接入 · 白灯常亮' : data.clients < 0 ? 'Wi‑Fi 接入数读取中' : '暂无 Wi‑Fi 终端';
    const cellular = !data.policy.cellular ? '蜂窝灯由原厂控制' : data.simMissing ? 'SIM 未识别 · 红灯告警' :
      data.noService ? 'SIM 就绪 · 无蜂窝服务 · 红灯告警' : data.cellUnavailable ?
      'SIM 就绪 · 数据不可用 · ' + (data.noDataLight === 'pink' ? '粉灯常亮' : '白灯双闪') : !data.radio ?
      '暂无 4G 或 5G 数据连接' + (cellAlternates ? ' · 白灯常亮' : '') :
      data.blinkHz ? data.radio + ' · ' + (cellAlternates ? '蓝白交替闪烁' : radioColor + '灯闪烁') +
        ' · ' + number(data.rate / 1024, ' KiB/s', 1) + ' · ' + data.blinkHz + ' Hz' :
      data.radio + ' 已连接 · ' + (cellAlternates ? '蓝' : radioColor) + '灯常亮';
    const preview = data.preview ? (data.preview.group === 'wifi' ? 'Wi-Fi' : '蜂窝') + '灯试亮 · ' + data.preview.color + '色' : '';
    text = [preview, wifi, cellular, data.fault].filter(Boolean).join(' / ');
  }
  if (output.textContent !== text) output.textContent = text;
}

const indicatorColorLabels = {white:'白色',blue:'蓝色',red:'红色',pink:'粉色（红＋白）',orange:'红白混合',cyan:'蓝白混合',purple:'红蓝混合'};

function indicatorPreview(path, label, values, feedback) {
  const button = actionButton(label);
  button.addEventListener('click', async () => {
    button.disabled = true;
    try {
      await post(path, {preview:values()});
      feedback.textContent = '试亮 6 秒，之后恢复原灯光';
    } catch (error) { feedback.textContent = error.message; }
    finally { button.disabled = false; }
  });
  return button;
}

function indicatorPicker(values, placeholder) {
  const select = document.createElement('select');
  select.append(...Object.entries(values).map(([value, title]) => new Option(title,value)));
  return {select, rendered:themedSelect(select,placeholder)};
}

function networkIndicatorSettings() {
  const card = block('网络指示灯', 'network-indicators');
  const section = card.querySelector('[data-monitor-rows]');
  const status = document.createElement('p');
  status.className = 'field-note';
  status.dataset.networkIndicatorStatus = '';
  status.textContent = '正在读取指示灯状态';
  const form = document.createElement('form');
  const fields = document.createElement('fieldset');
  fields.disabled = true;
  const wifi = document.createElement('input');
  const cellular = document.createElement('input');
  wifi.type = cellular.type = 'checkbox';
  const actions = document.createElement('div');
  actions.className = 'advanced-actions';
  const save = actionButton('保存设置');
  save.type = 'submit';
  const feedback = document.createElement('output');
  feedback.setAttribute('aria-live', 'polite');
  actions.append(save, feedback);
  fields.append(switchRow(zte ? '热点指示灯' : '热点接入提示', wifi), switchRow('蜂窝连接提示', cellular));
  const pickers = {};
  if (zte) {
    const settings = document.createElement('div');
    settings.className = 'advanced-fields';
    const wifiColors = {white:'白色',blue:'蓝色'};
    const cellColors = {...wifiColors};
    for (const [key,label,options] of [
      ['wifiColor','Wi-Fi 灯颜色（单色）',wifiColors], ['wifiMode','Wi-Fi 灯行为',{'client-steady':'接入蓝灯 · 空闲白灯',steady:'热点开启即常亮',blink:'单色接入闪烁','alternate-blink':'接入后蓝白交替'}],
      ['cellColor','蜂窝灯颜色（单色）',cellColors],
      ['cellMode','蜂窝灯行为',{traffic:'单色随流量闪烁',steady:'连接时常亮',alternate:'随流量蓝白交替'}],
    ]) {
      const picker = pickers[key] = indicatorPicker(options,label);
      settings.append(field(label,picker.rendered));
    }
    fields.append(settings);
    for (const [label, group, key] of [['试亮热点','wifi','wifiColor'],
      ['试亮蜂窝','cellular','cellColor']]) {
      actions.insertBefore(indicatorPreview('network/indicators', label, () => ({group,color:pickers[key].select.value}), feedback), feedback);
    }
  }
  fields.append(actions);
  form.append(fields);
  section.append(status, form);
  tip(section, zte ? '热点默认无终端时白灯常亮，有终端接入时蓝灯常亮。蜂窝灯统一配置，SIM 就绪但数据不可用时优先显示告警灯光。' :
    '有终端接入时 Wi‑Fi 灯常亮。蜂窝指示灯随该数据连接的收发速率闪烁，空闲时常亮。');
  const apply = (data, saved = false) => {
    showNetworkIndicators(status, data);
    syncValue(wifi, data.policy.wifi, saved);
    syncValue(cellular, data.policy.cellular, saved);
    if (pickers.cellColor && Array.isArray(data.cellColors)) {
      const select = pickers.cellColor.select;
      if (Array.from(select.options).map(option => option.value).join() !== data.cellColors.join()) {
        select.replaceChildren(...data.cellColors.map(color => new Option(indicatorColorLabels[color], color)));
      }
    }
    for (const [key,{select}] of Object.entries(pickers)) {
      syncValue(select, data.policy[key], saved);
      syncPickers.get(select)?.();
    }
    fields.disabled = !data.supported;
  };
  let saving = false;
  readCard(card, 'network/indicators', data => { if (!saving) apply(data); }, status);
  form.addEventListener('submit', async event => {
    event.preventDefault();
    saving = true;
    event.stopPropagation();
    fields.disabled = true;
    showSaveResult(feedback, 'pending');
    try {
      const values = {wifi:wifi.checked, cellular:cellular.checked};
      for (const [key,{select}] of Object.entries(pickers)) values[key] = select.value;
      apply(await (await post('network/indicators', values)).json(), true);
      showSaveResult(feedback, 'success');
    } catch (error) {
      fields.disabled = false;
      showSaveResult(feedback, 'error', error);
    } finally { saving = false; }
  });
  return card;
}

function showBatteryIndicator(output, data) {
  if (Number(output.dataset.sampledAt || 0) > data.sampledAt) return;
  output.dataset.sampledAt = data.sampledAt;
  const {supported, temperature, level, fault, color, preview, percent} = data;
  const factory = data.factory && !data.powerSaving;
  const state = !supported ? '电池灯驱动暂不可用' : fault || (level === 'saving-off' ? '省电熄灯' : factory ? '原厂控制 · 已保留自定义设置' :
    preview ? preview + ' · 正在试亮' : level === 'red' ? (color || '红灯') + ' · 严重高温' : level === 'orange' ? (color || '橙灯') + ' · 高温' :
    level === 'charge-flash' ? '蓝白交替 · 充电中' :
    level === 'charging' ? color + ' · 充电中' : level === 'full' ? color + ' · 已充满' :
    level === 'low' ? color + ' · 低电量' :
    level === 'mid' || level === 'upper' ? color + ' · 电量 ' + percent + '%' :
    Number.isFinite(temperature) ? '由原厂控制' : '电池温度读取中');
  const text = [factory ? '' : number(temperature, ' °C', 1), state].filter(Boolean).join(' · ');
  if (output.textContent !== text) output.textContent = text;
}

function batteryIndicatorSettings() {
  const card = block(zte ? '电池指示灯' : '电池温度指示灯', 'battery-indicator');
  const section = card.querySelector('[data-monitor-rows]');
  const form = document.createElement('form');
  const enabled = document.createElement('input');
  enabled.type = 'checkbox';
  const high = percentInput();
  const critical = percentInput();
  for (const input of [high, critical]) {
    input.min = 30;
    input.max = 65;
  }
  const fields = document.createElement('div');
  fields.className = 'advanced-fields';
  fields.append(field(zte ? '高温（°C）' : '高温 · 橙灯（°C）', high), field(zte ? '严重高温（°C）' : '严重高温 · 红灯（°C）', critical));
  const pickers = {};
  const capacityLamp = document.createElement('input');
  const chargeFlash = document.createElement('input');
  capacityLamp.type = chargeFlash.type = 'checkbox';
  const lowMax = percentInput();
  const midMax = percentInput();
  lowMax.min = '0';
  lowMax.max = midMax.max = '99';
  if (zte) {
    fields.append(field('低电量档上限（%）', lowMax), field('中电量档上限（%）', midMax));
    for (const [key,label,fallback] of [
      ['highColor','高温颜色','orange'], ['criticalColor','严重高温颜色','red'],
      ['lowColor','低电量颜色','red'], ['midColor','中电量颜色','pink'], ['upperColor','高电量颜色','white'],
      ['chargingColor','备用充电颜色',''], ['fullColor','满电时指定颜色',''],
    ]) {
      const colors = fallback ? indicatorColorLabels : {'':'随电量或原厂',...indicatorColorLabels};
      const picker = pickers[key] = {...indicatorPicker(colors,label),fallback};
      fields.append(field(label,picker.rendered));
    }
  }
  const state = document.createElement('output');
  state.dataset.batteryIndicatorStatus = '';
  state.className = 'field-note';
  state.setAttribute('aria-live', 'polite');
  state.textContent = '正在读取灯光状态';
  const feedback = document.createElement('output');
  feedback.setAttribute('aria-live', 'polite');
  const save = actionButton('保存设置');
  save.type = 'submit';
  const actions = document.createElement('div');
  actions.className = 'advanced-actions';
  actions.append(save);
  if (zte) actions.append(indicatorPreview('battery/indicator','试亮高温',() => pickers.highColor.select.value,feedback),
    indicatorPreview('battery/indicator','试亮临界',() => pickers.criticalColor.select.value,feedback),
    indicatorPreview('battery/indicator','试亮电量',() => pickers.midColor.select.value,feedback));
  actions.append(feedback);
  const controls = document.createElement('fieldset');
  controls.disabled = true;
  const switches = document.createElement('div');
  switches.className = 'zte-battery-indicator-switches';
  switches.append(switchRow('启用温度提示', enabled));
  if (zte) switches.append(switchRow('按电量显示', capacityLamp), switchRow('充电蓝白交替', chargeFlash));
  controls.append(switches, fields, actions);
  form.append(state, controls);
  section.append(form);
  tip(section, zte ? '档位包含上限值。优先级依次为严重高温、低电量、高温、充电蓝白交替、普通电量。粉色使用红白通道混光。' :
    '温度提示优先于充电和电量灯光，每档回落 2 °C 后切换，恢复正常后由原厂控制。');
  const apply = (data, saved = false) => {
    showBatteryIndicator(state, data);
    syncValue(enabled, data.policy.enabled, saved);
    syncValue(high, data.policy.high, saved);
    syncValue(critical, data.policy.critical, saved);
    if (zte) {
      syncValue(capacityLamp, data.policy.capacityLamp, saved);
      syncValue(chargeFlash, data.policy.chargeFlash, saved);
      syncValue(lowMax, data.policy.lowMax, saved);
      syncValue(midMax, data.policy.midMax, saved);
    }
    for (const [key,{select,fallback}] of Object.entries(pickers)) {
      syncValue(select, data.policy[key] || fallback, saved);
      syncPickers.get(select)?.();
    }
    controls.disabled = !data.supported;
  };
  let saving = false;
  readCard(card, 'battery/indicator', data => { if (!saving) apply(data); }, state);
  form.addEventListener('submit', async event => {
    event.preventDefault();
    saving = true;
    controls.disabled = true;
    showSaveResult(feedback, 'pending');
    try {
      const policy = {enabled:enabled.checked, high:high.valueAsNumber, critical:critical.valueAsNumber};
      if (zte) Object.assign(policy, {capacityLamp:capacityLamp.checked, chargeFlash:chargeFlash.checked,
        lowMax:lowMax.valueAsNumber, midMax:midMax.valueAsNumber});
      for (const [key,{select}] of Object.entries(pickers)) policy[key] = select.value;
      apply(await (await post('battery/indicator', policy)).json(), true);
      showSaveResult(feedback, 'success');
    } catch (error) {
      controls.disabled = false;
      showSaveResult(feedback, 'error', error);
    } finally { saving = false; }
  });
  return card;
}

function mountBatteryPolicy(page) {
  if (!password || page.querySelector('#zte-battery-policy')) return;
  const form = document.createElement('form');
  form.id = 'zte-battery-policy';
  form.className = 'zte-battery-policy';
  const switchInput = document.createElement('input');
  switchInput.type = 'checkbox';
  const low = percentInput();
  const high = percentInput();
  const fields = document.createElement('div');
  fields.className = 'advanced-fields';
  fields.append(field('低于此电量时通知（%）', low), field('达到此电量时通知（%）', high));
  const save = actionButton('保存通知');
  save.type = 'submit';
  save.disabled = true;
  const output = document.createElement('output');
  output.setAttribute('aria-live', 'polite');
  const feedback = document.createElement('output');
  const heat = document.createElement('p');
  heat.className = 'field-note';
  const apply = ({ policy, lastSent, error, temperature }, saved = false) => {
    syncValue(switchInput, policy.enabled, saved);
    syncValue(low, policy.low, saved);
    syncValue(high, policy.high, saved);
    const state = lastSent ? '上次通知 ' + new Date(lastSent).toLocaleString() : '';
    output.textContent = error || state;
    if (temperature) {
      const sent = temperature.lastSent ? '上次高温通知 ' + new Date(temperature.lastSent).toLocaleString() : '';
      setText(heat, ['温度通知 ' + temperature.high + ' °C 高温 / ' + temperature.critical + ' °C 临界',
        !temperature.enabled ? '已关闭' : temperature.configured ? temperature.error || sent : '等待配置 Bark'].filter(Boolean).join(' · '));
    }
  };
  form.append(switchRow('电量通知', switchInput), fields, save, feedback, output, heat);
  page.append(form);
  let saving = false;
  form.addEventListener('submit', async (event) => {
    saving = true;
    event.preventDefault();
    save.disabled = true;
    showSaveResult(feedback, 'pending');
    try {
      apply(await (await post('battery/alerts', {
        enabled: switchInput.checked, low: low.valueAsNumber, high: high.valueAsNumber,
      })).json(), true);
      showSaveResult(feedback, 'success');
    } catch (error) {
      showSaveResult(feedback, 'error', error);
    } finally {
      saving = false;
      save.disabled = false;
    }
  });
  readCard(form, 'battery/alerts', data => {
    if (saving) return;
    apply(data);
    save.disabled = false;
  }, output);
}

function renderTailPeers(list, summary, nodes) {
  const online = nodes.filter(node => node.Online).length;
  setText(summary, nodes.length ? nodes.length + ' 个节点 · ' + online + ' 个在线' : '暂无其他节点');
  list.hidden = nodes.length === 0;
  const peerKey = node => node.ID || node.PublicKey || node.DNSName || node.TailscaleIPs?.[0] || node.HostName;
  syncList(list, nodes, peerKey, () => {
    const row = document.createElement('li');
    row.className = 'zte-tail-peer';
    const icon = document.createElement('span');
    icon.className = 'zte-tail-peer-icon';
    icon.innerHTML = glyph('devices');
    const identity = document.createElement('div');
    identity.className = 'zte-tail-peer-name';
    identity.append(document.createElement('strong'), document.createElement('small'));
    const addresses = document.createElement('div');
    addresses.className = 'zte-tail-peer-addresses';
    const state = document.createElement('span');
    state.className = 'zte-tail-peer-state';
    row.append(icon, identity, addresses, state);
    return row;
  }, (row, node) => {
    const [, identity, addresses, state] = row.children;
    const [name, hostname] = identity.children;
    const dns = (node.DNSName || '').replace(/\.$/, '');
    setText(name, node.HostName || dns || '未命名节点');
    hostname.hidden = !dns || dns === name.textContent;
    setText(hostname, dns);
    syncList(addresses, node.TailscaleIPs?.length ? node.TailscaleIPs : [''], ip => ip, ip => {
      const address = document.createElement('div');
      if (!ip) {
        address.textContent = '暂无地址';
        return address;
      }
      const family = document.createElement('small');
      family.textContent = ip.includes(':') ? 'IPv6' : 'IPv4';
      const value = document.createElement('code');
      value.textContent = ip;
      address.append(family, value);
      return address;
    }, () => {});
    state.dataset.online = String(!!node.Online);
    setText(state, node.Online ? '在线' : '离线');
  });
}

function mountTailscale(container) {
  const card = document.createElement('div');
  card.id = 'zte-tailscale';
  const connection = document.createElement('section');
  connection.className = 'panel form-panel zte-tail-connection';
  const title = document.createElement('h2');
  title.textContent = 'Tailscale 网络';
  const status = document.createElement('p');
  status.setAttribute('aria-live', 'polite');
  const selfAddresses = document.createElement('dl');
  selfAddresses.className = 'zte-tail-addresses';
  const [selfIP, selfDNS] = ['Tailscale IP', '本机域名'].map(label => {
    const term = document.createElement('dt');
    term.textContent = label;
    const value = document.createElement('dd');
    value.textContent = '读取中';
    selfAddresses.append(term, value);
    return value;
  });
  const auth = document.createElement('a');
  auth.target = '_blank';
  auth.rel = 'noopener noreferrer';
  auth.className = 'button primary';
  auth.dataset.actionTone = 'green';
  auth.textContent = '打开授权';
  auth.setAttribute('aria-label', '打开 Tailscale 授权页面');
  auth.style.display = 'none';
  const actions = document.createElement('div');
  actions.className = 'advanced-actions';
  const autoStart = document.createElement('input');
  autoStart.type = 'checkbox';
  autoStart.disabled = true;
  const startupRow = switchRow('开机自启', autoStart);
  startupRow.classList.add('zte-tail-autostart');
  const startupText = document.createElement('output');
  startupText.className = 'zte-tail-startup-help';
  startupText.setAttribute('aria-live', 'polite');
  const peers = document.createElement('ul');
  peers.className = 'zte-tail-peers';
  peers.setAttribute('aria-label', 'Tailscale 节点');
  const peerSummary = document.createElement('p');
  peerSummary.className = 'zte-tail-peer-summary';
  const nodesCard = block('Tailscale 节点', 'tail-nodes');
  nodesCard.hidden = true;
  nodesCard.querySelector('.advanced-content').append(workspaceSummary('节点状态', peerSummary), peers);
  const connect = actionButton('连接');
  connect.dataset.tailConnect = '';
  const disconnect = actionButton('断开');
  const refresh = actionButton('刷新状态');
  const logout = actionButton('退出登录');
  const resetLogin = actionButton('重置登录');
  const loginFeedback = document.createElement('output');
  loginFeedback.className = 'zte-save-feedback';
  const buttons = [connect, disconnect, refresh, logout, resetLogin];
  const refreshGroup = document.createElement('div');
  refreshGroup.className = 'zte-tail-refresh';
  refreshGroup.append(refresh, startupRow);
  actions.append(connect, disconnect, refreshGroup, logout, resetLogin);
  const form = document.createElement('form');
  form.className = 'advanced-fields zte-tail-config';
  const edited = new Set();
  for (const type of ['input', 'change']) {
    form.addEventListener(type, event => {
      edited.add(event.target);
      event.stopPropagation();
    });
  }
  const hostname = document.createElement('input');
  hostname.placeholder = '留空使用系统节点名';
  const server = document.createElement('input');
  server.type = 'url';
  server.placeholder = '留空使用官方协调服务';
  const socks = document.createElement('input');
  socks.type = 'number';
  socks.min = 1024;
  socks.max = 65535;
  socks.required = true;
  socks.value = 1055;
  const acceptDNS = document.createElement('input');
  acceptDNS.type = 'checkbox';
  const acceptRoutes = document.createElement('input');
  acceptRoutes.type = 'checkbox';
  const exitNode = document.createElement('input');
  exitNode.placeholder = 'Tailnet IP 或节点名称';
  const exitLAN = document.createElement('input');
  exitLAN.type = 'checkbox';
  const advertiseRoutes = document.createElement('textarea');
  advertiseRoutes.placeholder = '例如 192.168.43.0/24，多个子网用逗号分隔';
  const advertiseExit = document.createElement('input');
  advertiseExit.type = 'checkbox';
  const configSave = actionButton('保持配置');
  configSave.type = 'submit';
  configSave.disabled = true;
  const configFeedback = document.createElement('output');
  configFeedback.setAttribute('aria-live', 'polite');
  const updateButton = actionButton('检查更新');
  const updateOutput = document.createElement('output');
  let updateTimer;
  const pollUpdate = async () => {
    if (!canPoll(card, pollUpdate)) return;
    try { showUpdate(await (await post('tailscale', {action:'update-status'})).json()); }
    catch (error) { updateOutput.textContent = error.message; updateButton.disabled = false; }
  };
  const showUpdate = state => {
    clearTimeout(updateTimer);
    updateOutput.textContent = state?.message || '更新来源 pkgs.tailscale.com';
    updateButton.disabled = !!state?.running;
    if (state?.running && canPoll(card, pollUpdate)) updateTimer = setTimeout(pollUpdate, 1500);
  };
  updateButton.addEventListener('click', async () => {
    try { showUpdate(await (await post('tailscale', { action: 'update' })).json()); }
    catch (error) { updateOutput.textContent = error.message; }
  });
  const toggles = document.createElement('div');
  toggles.className = 'zte-tail-switches';
  for (const [label, toggle] of [
    ['接收 Tailscale DNS', acceptDNS], ['接收子网路由', acceptRoutes],
    ['使用出口节点时允许访问本地局域网', exitLAN], ['将本机公布为出口节点', advertiseExit],
  ]) {
    const row = switchRow(label, toggle);
    row.classList.add('setting-toggle');
    toggles.append(row);
  }
  const fields = document.createElement('div');
  fields.className = 'zte-tail-fields';
  fields.append(field('节点名称', hostname), field('HTTPS 协调服务器 / Headscale', server),
    field('本机 SOCKS5 端口', socks), field('使用出口节点',exitNode),
    field('公布本机子网（CIDR）',advertiseRoutes));
  const configActions = document.createElement('div');
  configActions.className = 'advanced-actions zte-tail-config-actions';
  configActions.append(configSave, configFeedback);
  form.append(fields, toggles, configActions);
  const settingsFields = [[hostname,'hostname'],[server,'loginServer'],[socks,'socksPort'],[exitNode,'exitNode'],
    [advertiseRoutes,'advertiseRoutes'],[acceptDNS,'acceptDNS'],[acceptRoutes,'acceptRoutes'],
    [exitLAN,'exitNodeAllowLAN'],[advertiseExit,'advertiseExitNode']];
  let configLoaded = false, configSaving = false, configRevision = 0;
  const applySettings = (settings, force = false) => {
    for (const [input, key] of settingsFields) {
      if (force || !edited.has(input)) syncValue(input, settings[key], force);
    }
    if (force) edited.clear();
    configLoaded = true;
    configSave.disabled = configSaving;
  };
  form.addEventListener('submit', async event => {
    event.preventDefault();
    event.stopPropagation();
    if (!configLoaded || configSaving) return;
    configRevision++;
    configSaving = configSave.disabled = true;
    for (const [input] of settingsFields) input.disabled = true;
    showSaveResult(configFeedback, 'pending');
    try {
      const data = await (await post('tailscale', { action: 'settings', hostname: hostname.value, loginServer: server.value, socksPort: socks.valueAsNumber,
        acceptDNS: acceptDNS.checked, acceptRoutes: acceptRoutes.checked,exitNode:exitNode.value,exitNodeAllowLAN:exitLAN.checked,
        advertiseRoutes:advertiseRoutes.value,advertiseExitNode:advertiseExit.checked })).json();
      applySettings(data.settings, true);
      showSaveResult(configFeedback, 'success', '重新连接内置核心后生效');
    } catch (error) { showSaveResult(configFeedback, 'error', error); }
    finally {
      configSaving = configSave.disabled = false;
      for (const [input] of settingsFields) input.disabled = false;
    }
  });
  const label = {
    Stopped: '已停止', NoState: '尚未连接', NeedsLogin: '等待授权', NeedsMachineAuth: '等待管理员批准',
    Starting: '正在连接', Running: '运行中', Unavailable: '状态读取中',
  };
  let canToggle = false;
  let canLogout = false, canResetLogin = false;
  let savedAutoStart = false;
  let backend = '';
  let statusTimer;
  let statusAttempts = 0;
  let loading = false;
  const waiting = ['Starting', 'NeedsLogin', 'NeedsMachineAuth'];
  const read = registerRefresh(connection, () => update(), () => update('', undefined, true));
  let statusRevision = 0;
  let liveRequest = false;
  async function update(action = '', enabled, background = false) {
    if (loading || !card.isConnected || background && liveRequest) return false;
    if (background) liveRequest = true;
    else loading = true;
    const current = ++statusRevision;
    const revision = configRevision;
    const loginAction = action === 'logout' ? '退出登录' : action === 'reset-login' ? '重置登录' : '';
    clearTimeout(statusTimer);
    if (action) statusAttempts = 0;
    if (!background) {
      for (const button of buttons) button.disabled = true;
      autoStart.disabled = true;
    }
    if (action === 'connect') connect.textContent = '连接中…';
    if (loginAction) showSaveResult(loginFeedback, 'pending', '', loginAction);
    try {
      const data = await (await post('tailscale', {action, enabled, ...(background ? {statusOnly:true} : {}), ...(loginAction ? {confirmed:true} : {})}, loginAction ? 30000 : 18000)).json();
      if (!card.isConnected || current !== statusRevision) return false;
      backend = data.backend;
      if (!background && data.settings && !configSaving && revision === configRevision) applySettings(data.settings);
      if (data.update) showUpdate(data.update);
      const owned = data.source === 'ZTE-U30Air-Tool';
      canLogout = data.canLogout === true;
      canResetLogin = data.canResetLogin === true;
      if (!background) {
        savedAutoStart = !!data.autoStart;
        autoStart.checked = savedAutoStart;
      }
      canToggle = owned && (savedAutoStart || data.backend === 'Running');
      setText(startupText, !owned ? '当前由独立 Magisk 模块管理。'
        : canToggle ? '关闭后，下次开机将手动连接。' : '连接后可开启。');
      const self = data.self?.HostName;
      const mode = owned ? '内置用户态' : '独立 Magisk 模块';
      setText(status, [label[data.backend] || data.backend, mode, self, data.version].filter(Boolean).join(' · '));
      setText(selfIP, data.self?.TailscaleIPs?.join(' · ') || '未分配');
      setText(selfDNS, data.self?.DNSName?.replace(/\.$/, '') || '未分配');
      if (loginAction) showSaveResult(loginFeedback, 'success', data.message, loginAction);
      auth.style.display = data.authURL ? '' : 'none';
      if (data.authURL && auth.getAttribute('href') !== data.authURL) auth.href = data.authURL;
      else if (!data.authURL && auth.hasAttribute('href')) auth.removeAttribute('href');
      const nodes = data.peers || [];
      nodesCard.hidden = backend !== 'Running' && nodes.length === 0;
      renderTailPeers(peers, peerSummary, nodes);
    } catch (error) {
      if (current !== statusRevision) return false;
      if (action === 'autostart') {
        autoStart.checked = savedAutoStart;
        startupText.textContent = error.message;
      } else if (loginAction) {
        showSaveResult(loginFeedback, 'error', error, loginAction);
      } else if (!background || !backend) {
        setText(status, error.message);
      }
      return false;
    } finally {
      if (background) liveRequest = false;
      else loading = false;
      if (current === statusRevision && card.isConnected) {
        autoStart.disabled = !canToggle;
        for (const button of buttons) button.disabled = false;
        setText(connect, backend === 'Running' ? '已连接' : backend === 'Starting' ? '连接中…' : '连接');
        connect.disabled = backend === 'Running' || backend === 'Starting';
        connect.classList.toggle('zte-connected', backend === 'Running');
        disconnect.disabled = backend === 'Stopped' || backend === 'NoState';
        logout.disabled = !canLogout;
        resetLogin.disabled = !canResetLogin;
        if (waiting.includes(backend) && (backend !== 'NeedsLogin' || auth.hasAttribute('href')) && statusAttempts < 18) {
          statusAttempts++;
          const sample = () => { if (canPoll(card, sample)) void read(true); };
          statusTimer = setTimeout(sample, 5000);
        } else statusAttempts = 0;
      }
    }
  }
  autoStart.addEventListener('change', () => { void update('autostart', autoStart.checked); });
  connect.addEventListener('click', () => { void update('connect'); });
  disconnect.addEventListener('click', () => { void update('disconnect'); });
  refresh.addEventListener('click', () => { statusAttempts = 0; void read(); });
  for (const [button, action, message] of [
    [logout, 'logout', '退出 Tailscale 登录？当前 Tailscale 连接会断开，本机下次连接时需要重新授权。'],
    [resetLogin, 'reset-login', '清除内置 Tailscale 的本机登录资料？当前连接和开机自启将关闭，路由配置会保留。'],
  ]) {
    button.addEventListener('click', async () => {
      if (loading || !await confirmAction(message)) return;
      void update(action);
    });
  }
  const config = block('路由配置', 'tail-config');
  const configContent = config.querySelector('.advanced-content');
  configContent.append(form);
  tip(configContent, '公布的子网或出口节点需要在 Tailscale 控制台批准。内置核心以用户态运行，本机应用可通过 SOCKS5 使用其出站路由。');
  const upgrades = block('核心在线更新', 'tail-updates', true);
  const upgradeActions = document.createElement('div');
  upgradeActions.className = 'advanced-actions';
  updateOutput.textContent = '更新来源 pkgs.tailscale.com';
  upgradeActions.append(updateButton, updateOutput);
  upgrades.querySelector('.advanced-content').append(upgradeActions);
  connection.append(title, status, selfAddresses, actions, startupText, auth, loginFeedback);
  card.append(connection, config, nodesCard, upgrades);
  container.append(card);
  void read();
}

const syncPickers = new WeakMap();
let openedPicker;

function compactPickerLabel(target) {
  const name = document.createElement('span'), meta = document.createElement('span');
  name.className = 'zte-picker-label';
  meta.className = 'zte-picker-meta';
  target.append(name, meta);
  return (option, placeholder = '') => {
    const title = option?.label || placeholder;
    const hint = option?.hasAttribute('label') ? option.text : '';
    setText(name, title);
    if (name.title !== title) name.title = title;
    setText(meta, hint);
    meta.hidden = !hint;
  };
}

function themedSelect(select, placeholder, compact = false) {
  const picker = document.createElement('div');
  picker.className = compact ? 'zte-picker zte-picker-compact' : 'zte-picker';
  const button = actionButton('');
  button.className = 'select-trigger';
  button.setAttribute('aria-expanded','false');
  button.setAttribute('aria-haspopup','listbox');
  const label = document.createElement('span');
  label.className = 'select-value';
  const arrow = document.createElement('span');
  arrow.className = 'zte-picker-arrow';
  arrow.setAttribute('aria-hidden','true');
  button.append(label,arrow);
  picker.append(button,select);
  select.style.display = 'none';
  const renderCompact = compact ? compactPickerLabel(label) : null;
  const update = () => {
    const option = select.selectedOptions[0];
    if (renderCompact) renderCompact(option, placeholder);
    else setText(label, option?.textContent || placeholder);
    if (button.disabled !== select.disabled) button.disabled = select.disabled;
  };
  syncPickers.set(select,update);
  select.addEventListener('change',update);
  button.addEventListener('click', () => {
    if (openedPicker?.button === button) { openedPicker.close(); return; }
    openedPicker?.close();
    const list = document.createElement('div');
    list.className = compact ? 'zte-picker-list zte-picker-compact-list' : 'zte-picker-list';
    list.setAttribute('role','listbox');
    const rect = button.getBoundingClientRect();
    const bounds = window.visualViewport;
    const left = (bounds?.offsetLeft || 0) + 8;
    const right = left - 16 + (bounds?.width || document.documentElement.clientWidth);
    const top = bounds?.offsetTop || 0;
    const bottom = top + (bounds?.height || window.innerHeight);
    const availableWidth = Math.max(0, right - left);
    const below = bottom - rect.bottom - 14, above = rect.top - top - 14;
    list.style.minWidth = Math.min(rect.width, availableWidth) + 'px';
    list.style.maxWidth = availableWidth + 'px';
    if (below >= 180 || below >= above) {
      list.style.top = rect.bottom + 6 + 'px';
      list.style.maxHeight = 'min(var(--choice-max-height), ' + Math.max(0, below) + 'px)';
    } else {
      list.style.bottom = window.innerHeight - rect.top + 6 + 'px';
      list.style.maxHeight = 'min(var(--choice-max-height), ' + Math.max(0, above) + 'px)';
    }
    const close = (focus = false) => {
      list.remove();
      button.setAttribute('aria-expanded','false');
      if (openedPicker?.button === button) openedPicker = undefined;
      if (focus && button.isConnected) button.focus({preventScroll:true});
      queueMicrotask(resumeDeferredRefreshes);
    };
    function addOptions(parent) {
      for (const option of parent.children) {
        if (option.tagName === 'OPTGROUP') {
          const section = document.createElement('span');
          section.className = 'zte-picker-group';
          section.textContent = option.label;
          list.append(section);
          addOptions(option);
        } else if (!option.disabled) {
          const item = actionButton('');
          item.className = 'choice-option';
          if (compact) compactPickerLabel(item)(option);
          else {
            const text = document.createElement('span');
            text.className = 'zte-picker-label';
            setText(text, option.label);
            item.append(text);
          }
          item.insertAdjacentHTML('beforeend', glyph('check'));
          item.setAttribute('role','option');
          item.setAttribute('aria-selected',String(option.value === select.value));
          item.addEventListener('click', () => {
            select.value = option.value;
            select.dispatchEvent(new Event('change',{bubbles:true}));
            close(true);
          });
          list.append(item);
        }
      }
    }
    addOptions(select);
    const host = button.closest('dialog') || document.body;
    host.append(list);
    const width = list.getBoundingClientRect().width;
    list.style.left = Math.max(left, Math.min(rect.left, right - width)) + 'px';
    openedPicker = {button,list,close};
    button.setAttribute('aria-expanded','true');
    list.addEventListener('keydown',event => {
      if (event.key !== 'ArrowDown' && event.key !== 'ArrowUp') return;
      const choices = [...list.querySelectorAll('button')];
      if (!choices.length) return;
      event.preventDefault();
      const i = choices.indexOf(document.activeElement);
      choices[(i + (event.key === 'ArrowDown' ? 1 : choices.length - 1)) % choices.length]?.focus();
    });
    const selected = list.querySelector('[aria-selected="true"]') || list.querySelector('button');
    if (selected) {
      list.scrollTop = Math.max(0, selected.offsetTop - list.clientHeight / 2 + selected.offsetHeight / 2);
      selected.focus({preventScroll:true});
    }
  });
  update();
  return picker;
}

document.addEventListener('pointerdown',event => {
  if (openedPicker && !openedPicker.button.contains(event.target) && !openedPicker.list.contains(event.target)) openedPicker.close();
},true);
document.addEventListener('keydown',event => {
  if (event.key === 'Escape' && openedPicker) {
    event.preventDefault();
    event.stopPropagation();
    openedPicker.close(true);
  }
},true);
window.addEventListener('resize',()=>openedPicker?.close());
window.visualViewport?.addEventListener('resize',()=>openedPicker?.close());
window.addEventListener('scroll',event=>{
  if (openedPicker && (!(event.target instanceof Node) || !openedPicker.list.contains(event.target))) openedPicker.close();
},true);

const presetGroups = [
  ['设备状态', [
    ['AT','连通性'],['ATI','模块信息'],['AT+CGSN','当前 IMEI'],['AT+ICCID','ICCID'],['AT+CIMI','IMSI'],
    ['AT+CSQ','信号'],['AT+COPS?','运营商 / 网络模式'],['AT+CREG?','注册状态'],
    ['AT+CGMR','固件版本'],['AT+CGDCONT?','APN'],['AT+CESQ','扩展信号'],
    ['AT+CEREG?','LTE 注册'],['AT+C5GREG?','5G 注册'],['AT+CGEQOSRDP=1','LTE QoS'],['AT+C5GQOSRDP','5G QoS'],
  ]],
  ['网络控制', [
    ['AT+CFUN=0','飞行模式 ON'],['AT+CFUN=1','飞行模式 OFF'],['AT+CFUN=1,1','重启模组'],
    ['AT+CGATT?','附着状态'],['AT+CGATT=0','脱附'],['AT+CGATT=1','附着'],
  ]],
  ['短信 / USSD', [
    ['AT+CMGL=4','列出短信'],['AT+CMGR=1','读取短信示例'],['AT+CMGD=1,4','删除所有基带短信'],
    ['AT+CUSD=1,"*100#",15','USSD 示例'],['AT+CUSD=2','结束 USSD'],
  ]],
];

const ztePresetGroups = [
  ['设备识别', [
    ['AT','连通性'],['AT+CGMR','固件版本'],['AT+CGSN','当前卡槽 IMEI'],['AT+CCID','ICCID'],['AT+CIMI','IMSI'],['AT+CPIN?','SIM 状态'],
  ]],
  ['展锐 IMEI', [
    ['AT+SPIMEI?','读取设备 IMEI'],['AT+SPIMEI=0,"<15 位 IMEI>"','卡槽 1 写入模板'],['AT+SPIMEI=1,"<15 位 IMEI>"','卡槽 2 写入模板'],
  ]],
  ['蜂窝网络', [
    ['AT+CSQ','信号'],['AT+CESQ','扩展信号'],['AT+COPS?','运营商'],['AT+CREG?','注册状态'],
    ['AT+CEREG?','LTE 注册'],['AT+C5GREG?','5G 注册'],['AT+CGATT?','附着状态'],
    ['AT+CFUN?','射频状态'],['AT+CGDCONT?','APN'],['AT+CGEQOSRDP=1','LTE QoS'],['AT+C5GQOSRDP','5G QoS'],
  ]],
  ['短信', [['AT+CMGF?','短信模式'],['AT+CPMS?','短信存储']]],
];

function mountATPresets(page) {
  const input = page.querySelector('#at-command');
  const examples = page.querySelector('.at-examples');
  if (zte && examples && !examples.dataset.zteAdapted) {
    examples.dataset.zteAdapted = 'true';
    const title = document.createElement('h3');
    title.textContent = '展锐 IMEI 指令示例';
    examples.replaceChildren(title);
    for (const [label, command] of [['查询', 'AT+SPIMEI?'],
      ['卡槽 1', 'AT+SPIMEI=0,"<15 位 IMEI>"'], ['卡槽 2', 'AT+SPIMEI=1,"<15 位 IMEI>"']]) {
      const row = document.createElement('div');
      const labelText = document.createElement('span');
      const code = document.createElement('code');
      labelText.textContent = label;
      code.textContent = command;
      row.append(labelText, code);
      examples.append(row);
    }
    const hint = document.createElement('p');
    hint.className = 'hint';
    hint.textContent = '替换模板中的占位符后才可发送。设备会要求确认写入。';
    examples.append(hint);
  }
  if (!input || page.querySelector('#zte-at-presets')) return;
  const original = input.closest('label');
  const send = input.form.querySelector('button[type="submit"]');
  if (!original || !send) return;
  const fill = command => {
    input.value = command;
    input.dispatchEvent(new Event('input',{bubbles:true}));
    input.focus();
  };
  const select = document.createElement('select');
  const none = new Option('常用命令','',true,true);
  none.disabled = true;
  select.append(none);
  for (const [groupName,presets] of (zte ? ztePresetGroups : presetGroups)) {
    const group = document.createElement('optgroup');
    group.label = groupName;
    for (const [code,name] of presets) group.append(new Option(name + ' (' + code + ')',code));
    select.append(group);
  }
  select.addEventListener('change',()=>fill(select.value));
  const timeout = document.createElement('input');
  timeout.id = 'zte-at-timeout';
  timeout.type = 'number';
  timeout.required = true;
  timeout.min = 1000;
  timeout.max = 20000;
  timeout.step = 1;
  timeout.value = '10000';
  original.querySelector('span').textContent = '命令';
  input.placeholder = '例如 AT+CSQ（可编辑）';
  const row = document.createElement('div');
  row.className = 'zte-at-fields';
  row.id = 'zte-at-presets';
  original.before(row);
  row.append(field('快捷指令模板',themedSelect(select,none.textContent)),original,field('超时（ms）',timeout),send);
  const quick = document.createElement('div');
  quick.className = 'zte-at-quick';
  quick.append('快捷指令');
  for (const command of (zte ? ['AT','AT+CSQ','AT+SPIMEI?','AT+CCID'] : ['AT','ATI','AT+CGSN','AT+ICCID'])) {
    const button = actionButton(command);
    button.addEventListener('click',()=>fill(command));
    quick.append(button);
  }
  row.after(quick);
}

const reservationMessages = {
  mount: '重启设备后加载固定 IP 配置',
  framework: '系统 DHCP 暂无固定租约，可在终端设置静态 IPv4',
  unavailable: '暂时无法确认热点 DHCP 状态',
  reload: '已保存，热点 DHCP 暂未重新加载，请重试',
  pool: '热点网段已变更，重启设备后重新加载 DHCP 地址池',
};

function mountHotspotReservations(devices) {
  if (!devices || !zte || devices.querySelector('[data-hotspot-reservations]')) return;
  const section = document.createElement('div');
  section.dataset.hotspotReservations = '';
  section.className = 'advanced-actions';
  section.hidden = true;
  const button = actionButton('启用固定IP');
  const release = actionButton('释放 IP');
  release.disabled = true;
  const state = document.createElement('output');
  state.setAttribute('aria-live', 'polite');
  const releaseResult = document.createElement('output');
  releaseResult.setAttribute('aria-live', 'polite');
  section.append(button, release, state, releaseResult);
  devices.append(section);
  let current;
  const run = async action => {
    button.disabled = true;
    try {
      const response = await post('devices/hotspot-dhcp', {action});
      current = await response.json();
      section.hidden = false;
      setText(button, current.staged ? '恢复默认' : '启用固定IP');
      button.dataset.actionTone = current.staged ? 'orange' : 'green';
      setText(state, current.active ? (current.staged ? '原厂热点固定 IP 已启用' : '恢复默认将在设备重启后生效') :
        current.staged ? '已配置，设备重启后验证 DHCP 是否接管' : '为普通热点启用固定 IP，设备重启后生效');
    } catch (error) {
      if (action !== 'status') showSaveResult(state, 'error', error);
    } finally {
      button.disabled = false;
      release.disabled = current?.canRelease !== true;
      release.title = release.disabled ? '需要已启用的固定 IP 或 Wi-Fi 中继' : '';
    }
  };
  button.addEventListener('click', () => { if (current) void run(current.staged ? 'cancel' : 'enable'); });
  release.addEventListener('click', async () => {
    if (!await confirmAction('解除当前未使用的固定 IP，并回收离线设备的 DHCP 租约？在线设备正在用的地址和已保存的名称会保留。')) return;
    button.disabled = release.disabled = true;
    showSaveResult(releaseResult, 'pending', '', '释放');
    try {
      const data = await (await post('devices/release-ip', {confirmed:true})).json();
      const [reservations, leases, pending] = [data.reservations, data.leases, data.pending].map(rows => rows?.length || 0);
      const summary = [reservations ? '解除固定 ' + reservations + ' 条' : '',
        leases ? '回收租约 ' + leases + ' 条' : '', pending ? '尚有 ' + pending + ' 条租约未确认释放' : ''].filter(Boolean).join(' · ');
      showSaveResult(releaseResult, pending ? 'error' : 'success', summary || '当前没有可释放的地址', pending ? '校验' : '释放');
    } catch (error) {
      showSaveResult(releaseResult, 'error', error, '释放');
    } finally {
      button.disabled = false;
      release.disabled = current?.canRelease !== true;
    }
  });
  void run('status');
}

function mountClientEditors(page) {
  const devices = page.querySelector('.devices-panel');
  mountHotspotReservations(devices);
  const existingNote = devices?.querySelector('.zte-static-ipv4-note');
  if (devices && clientIPv4) {
    const {gateway, mask, dns, poolStart, poolEnd} = clientIPv4;
    const note = existingNote || document.createElement('p');
    if (!existingNote) {
      note.className = 'field-note zte-static-ipv4-note';
      devices.append(note);
    }
    const pool = poolStart && poolEnd ? ' · DHCP 地址池 ' + poolStart + ' 至 ' + poolEnd : '';
    setText(note, '终端静态 IPv4 · 网关 ' + gateway + ' · 掩码 ' + mask + (dns ? ' · DNS ' + dns : '') + pool +
      '。请选择此网段内、DHCP 地址池之外且未使用的地址。');
  } else existingNote?.remove();
  for (const card of page.querySelectorAll('.devices-panel .client-card')) {
    const device = knownDevices.find(d=>d.mac && card.textContent.toLowerCase().includes(String(d.mac).toLowerCase()));
    if (!device) continue;
    const existing = card.querySelector('.zte-client-config');
    if (existing) {
      existing.updateDevice(device);
      continue;
    }
    const details = document.createElement('details');
    details.className = 'zte-client-config';
    const summary = document.createElement('summary');
    summary.textContent = '重命名 / 固定 IP';
    const form = document.createElement('form');
    form.className = 'advanced-fields';
    const name = document.createElement('input');
    name.maxLength = 60;
    const ip = document.createElement('input');
    ip.inputMode = 'decimal';
    const ipField = field('', ip);
    const save = actionButton('保存设置');
    save.type = 'submit';
    const result = document.createElement('output');
    result.setAttribute('aria-live','polite');
    let current, canReserve, reservationStatus = '';
    details.updateDevice = (fresh, force = false) => {
      if (fresh === current && !force) return;
      current = fresh;
      canReserve = !zte || current.reservationsReady !== false;
      name.placeholder = current.originalName || current.name || '';
      syncValue(name, current.alias, force);
      ip.placeholder = current.ipv4 || current.ip || '';
      ip.readOnly = !canReserve;
      syncValue(ip, canReserve ? current.fixedIP : ip.placeholder, force || !canReserve);
      setText(ipField.firstElementChild, canReserve ? '固定 IPv4（留空自动分配）' : '当前 IPv4');
      const nextStatus = !canReserve ? reservationMessages[current.reservationsStatus] || '自动固定 IPv4 暂不可用'
        : current.fixedIP ? reservationMessages[current.reservationsStatus] ||
          (current.fixedIP === ip.placeholder ? '客户端已使用固定 IP' : '固定 IP 等待客户端续租') : '';
      if (reservationStatus !== nextStatus) {
        reservationStatus = nextStatus;
        setText(result, nextStatus);
      }
    };
    details.updateDevice(device);
    form.append(field('设备名称',name),ipField,save,result);
    form.addEventListener('submit',async event=>{
      event.preventDefault();
      const fixedIP = canReserve ? ip.value.trim() : current.fixedIP || '';
      const ipChanged = fixedIP !== (current.fixedIP || '');
      save.disabled = true;
      showSaveResult(result, 'pending');
      try {
        const data = await (await post('devices/config',{mac:current.mac,name:name.value,fixedIP})).json();
        current.alias = data.preference.name || '';
        current.fixedIP = data.preference.fixedIP || '';
        current.reservationsStatus = data.reservationsStatus;
        details.updateDevice(current, true);
        const original = name.placeholder;
        const title = card.querySelector('h3');
        if (title && (current.alias || original)) title.textContent = current.alias || original;
        showSaveResult(result, 'success', canReserve && (ipChanged || current.fixedIP)
          ? reservationMessages[data.reservationsStatus] || (current.fixedIP === ip.placeholder
            ? '客户端已使用固定 IP' : '等待客户端续租')
          : '设备名称已更新');
      } catch(error) {
        showSaveResult(result, 'error', error);
      } finally { save.disabled = false; }
    });
    details.append(summary,form);
    card.append(details);
  }
}

const channels = {
  1: Array.from({ length: 14 }, (_, index) => index),
  2: [0, 36, 40, 44, 48, 149, 153, 157, 161],
};

function syncChannel(page) {
  const input = page.querySelector('#adv-wifi-radio-channel');
  const band = page.querySelector('#adv-wifi-radio-band');
  const bandTrigger = page.querySelector('#choice-trigger-adv-wifi-radio-band');
  if (!input || !bandTrigger || !band || !channels[band.value]) return;
  const pickerID = 'zte-wifi-channel';
  let select = page.querySelector('#' + pickerID);
  let trigger = page.querySelector('#choice-trigger-' + pickerID);
  const updateInput = () => {
    if (input.value === select.value) return;
    input.value = select.value;
    input.dispatchEvent(new Event('input', {bubbles:true}));
    input.dispatchEvent(new Event('change', {bubbles:true}));
  };
  if (!select) {
    select = document.createElement('select');
    select.id = pickerID;
    select.dataset.zteChannel = '';
    select.hidden = true;
    select.tabIndex = -1;
    select.setAttribute('aria-hidden','true');
    select.setAttribute('aria-label','信道');
    trigger = bandTrigger.cloneNode(true);
    trigger.id = 'choice-trigger-' + pickerID;
    trigger.dataset.action = 'choice:open:' + pickerID;
    trigger.disabled = false;
    trigger.setAttribute('aria-expanded','false');
    trigger.setAttribute('aria-label','信道');
    input.style.display = 'none';
    input.after(select,trigger);
    select.addEventListener('change',updateInput);
  }
  if (select.dataset.band !== band.value) {
    const previousBand = select.dataset.band;
    select.dataset.band = band.value;
    const options = channels[band.value];
    select.replaceChildren(...options.map(value => new Option(value === 0 ? '自动' : String(value), value)));
    if (input.value !== '' && !options.includes(Number(input.value)) && !previousBand) {
      select.add(new Option(input.value, input.value));
    }
    select.value = [...select.options].some(option => option.value === input.value) ? input.value : '0';
    if (previousBand) updateInput();
  } else if (input.value !== select.value && [...select.options].some(option => option.value === input.value)) {
    select.value = input.value;
  }
  const label = trigger?.querySelector('.select-value');
  const text = select.selectedOptions[0]?.textContent || '选择信道';
  if (label && label.textContent !== text) label.textContent = text;
}

app.addEventListener('scroll', event => {
  if (event.target === activeSidebar) rememberSidebarScroll();
}, {capture:true, passive:true});
app.addEventListener('focusin', event => {
  sidebarFocus = event.target.closest('.zte-console-sidebar .nav-item');
});
app.addEventListener('focusout', event => {
  const button = sidebarFocus;
  if (event.target !== button) return;
  queueMicrotask(() => {
    if (sidebarFocus === button && button.isConnected && document.activeElement !== button) sidebarFocus = undefined;
  });
});
app.addEventListener('click', event => {
  if (event.target.matches?.('label.field, label.field .zte-picker')) event.preventDefault();
  const deleteRead = event.target.closest('.sms-panel [data-action="delete-read"]');
  if (deleteRead) {
    event.preventDefault();
    event.stopImmediatePropagation();
    void deleteReadSMS(deleteRead);
    return;
  }
  if (activeSidebar?.contains(event.target)) rememberSidebarScroll();
  const page = app.querySelector('#page-content');
  if (page && event.target.closest('.page-heading .refresh, .page-heading [data-action="refresh"]')) {
    const mode = panel?.isConnected && panel.dataset.mode;
    if (['overview', 'battery', 'hardware', 'indicators', 'ssh', 'zte-extensions', 'zte-file-sharing', 'hosts', 'zte-hotspot-loc', 'calls'].includes(mode)) {
      event.preventDefault();
      event.stopImmediatePropagation();
    }
    refreshPageData(page);
    return;
  }
  const logout = event.target.closest('[data-action="logout"]');
  if (logout) {
    event.preventDefault();
    event.stopImmediatePropagation();
    void signOut(logout);
    return;
  }
  const custom = event.target.closest('[data-module], [data-jump]');
  if (custom) {
    event.preventDefault();
    event.stopPropagation();
    const route = custom.dataset.module || custom.dataset.jump;
    custom.closest('.zte-more-menu')?.close();
    if (route.startsWith('nav:')) nativePage(route.slice(4));
    else openModule(route, custom.dataset.view);
    return;
  }
  const native = event.target.closest('[data-action^="nav:"]');
  native?.closest('.zte-more-menu')?.close();
  if (native && moduleRoute()) {
    event.preventDefault();
    event.stopImmediatePropagation();
    const url = new URL(location.href);
    url.searchParams.delete('module');
    url.searchParams.delete('view');
    url.hash = native.dataset.action.slice(4);
    if (url.href !== location.href) window.history.pushState(null, '', url);
    window.dispatchEvent(new PopStateEvent('popstate', {state:window.history.state}));
  }
}, true);
app.addEventListener('change', scheduleSync);
app.addEventListener('focusout', () => queueMicrotask(resumeDeferredRefreshes));
app.addEventListener('submit', event => {
  const form = event.target;
  if (form.matches('[data-bark-save], [data-zte-save], [data-zte-sms-parameters]')) return;
  const action = form.dataset.submit;
  const path = action === 'adb:save' ? '/v1/adbd/settings'
    : action === 'save-forward' ? '/v1/settings'
    : action === 'et:save' || action === 'et:save-raw' ? '/v1/tail-net/settings'
    : action === 'save-wifi' || /^adv:save:(?!ussd$)/.test(action) ? '/v1/stock/set' : '';
  if (!path) return;
  const submission = nativeSave = {form, path};
  // Native forms may ask for confirmation before issuing the request.
  queueMicrotask(() => setTimeout(() => {
    if (nativeSave === submission) nativeSave = undefined;
  }, 1500));
}, true);
app.addEventListener('toggle', event => {
  const details = event.target;
  if (!details.matches?.('.sms-card > details[id^="message-"]')) return;
  syncSMSCard(details);
  if (details.open) void markViewedSMS(details);
}, true);
app.addEventListener('keydown', event => {
  if (event.key !== 'Enter' && event.key !== ' ') return;
  if (event.target.matches?.('.sms-avatar[data-sms-reply]')) {
    event.preventDefault();
    event.stopImmediatePropagation();
    if (!event.repeat) event.target.click();
  } else if (event.target.matches?.('#header-battery[data-jump]')) {
    event.preventDefault();
    event.target.click();
  }
}, true);
document.addEventListener('visibilitychange', () => {
  setSampling();
  queueHeader(0);
  resumeVisiblePolls();
  resumeDeferredRefreshes();
});
app.addEventListener('toggle', resumeVisiblePolls, true);
new MutationObserver(resumeVisiblePolls).observe(app, {attributes:true, attributeFilter:['hidden'], subtree:true});
window.addEventListener('online', () => {
  if (currentConnectionNotice()) queueHeader(0);
});
window.addEventListener('popstate', () => {
  rememberSidebarScroll();
  normalizeModuleURL();
  scheduleSync();
});
new MutationObserver(changes => {
  if (changes.some(change => !change.target.closest?.('#zte-device-monitor, #zte-tailscale, #zte-notifications, #zte-wifi-uplink, #zte-wifi-qr, #zte-volte, .zte-client-config'))) scheduleSync();
}).observe(app, {childList:true, subtree:true});
normalizeModuleURL();
sync();
