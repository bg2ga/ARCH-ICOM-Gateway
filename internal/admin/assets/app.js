'use strict';
let csrf = '';
let statusData = null;
let configLoaded = false;
let pollTimer = null;

const $ = (id) => document.getElementById(id);
const RADIO_PROFILES = {
  'IC-705': {emulatedCiv:'0xA4', realCiv:'0xA4', shim:false, baud:115200},
  'IC-7100': {emulatedCiv:'0x88', realCiv:'0x88', shim:false, baud:19200},
  'IC-7200': {emulatedCiv:'0x76', realCiv:'0x76', shim:false, baud:19200},
  'IC-7300': {emulatedCiv:'0x94', realCiv:'0x94', shim:false, baud:115200},
  'IC-7300MK2': {emulatedCiv:'0xB6', realCiv:'0x94', shim:true, baud:115200},
  'IC-7410': {emulatedCiv:'0x80', realCiv:'0x80', shim:false, baud:19200},
  'IC-7600': {emulatedCiv:'0x7A', realCiv:'0x7A', shim:false, baud:19200},
  'IC-7610': {emulatedCiv:'0x98', realCiv:'0x98', shim:false, baud:115200},
  'IC-7700': {emulatedCiv:'0x74', realCiv:'0x74', shim:false, baud:19200},
  'IC-7760': {emulatedCiv:'0xB2', realCiv:'0xB2', shim:false, baud:115200},
  'IC-7800': {emulatedCiv:'0x6A', realCiv:'0x6A', shim:false, baud:19200},
  'IC-7850': {emulatedCiv:'0x8E', realCiv:'0x8E', shim:false, baud:115200},
  'IC-7851': {emulatedCiv:'0x8E', realCiv:'0x8E', shim:false, baud:115200},
  'IC-905': {emulatedCiv:'0xAC', realCiv:'0xAC', shim:false, baud:115200},
  'IC-9100': {emulatedCiv:'0x7C', realCiv:'0x7C', shim:false, baud:19200},
  'IC-9700': {emulatedCiv:'0xA2', realCiv:'0xA2', shim:false, baud:115200}
};

function currentRadioLabel() {
  return statusData?.bridge?.model || $('emulated-model')?.value || '当前电台';
}

function applyRadioProfile(keepValues = false) {
  const id = $('emulated-model')?.value;
  const p = RADIO_PROFILES[id];
  const hint = $('modelHintText');
  if (!p) {
    if (hint) hint.textContent = '请选择实际电台型号，系统会填入对应的 CI-V 地址和常用串口参数。';
    $('applyDetectedModel')?.classList.add('hidden');
    return;
  }
  if (!keepValues) {
    $('emulated-civ').value = p.emulatedCiv;
    $('real-civ').value = p.realCiv;
    $('enable-mk2-shim').checked = !!p.shim;
    if (p.baud) {
      $('baud-rate').value = p.baud;
      $('serial-baud').value = p.baud;
    }
  }
  if (hint) hint.textContent = `${id}：客户端 CI-V ${$('emulated-civ').value}，电台 CI-V ${$('real-civ').value}，串口 ${$('serial-baud').value} bps。请按设备说明书核对连接参数。`;
  $('applyDetectedModel')?.classList.add('hidden');
}


function hardwareData() {
  return statusData?.hardware || {};
}

function hardwareDetected() {
  return statusData?.detected_radio || {};
}

function setSelectOptions(sel, items, autoLabel, current) {
  if (!sel) return;
  sel.innerHTML = `<option value="auto">${esc(autoLabel)}</option>` +
    items.map(item => `<option value="${esc(item.uid || item)}">${esc(item.name || item.uid || item)}</option>`).join('');
  if (current && [...sel.options].some(o => o.value === current)) sel.value = current;
  else sel.value = 'auto';
}

function syncHardwareSelectors() {
  const hw = hardwareData();
  const detected = hardwareDetected();
  const serialSel = $('serial-device');
  if (serialSel) {
    const current = serialSel.value;
    const detectedDevice = detected.device || hw.recommended_serial || '';
    setSelectOptions(serialSel, hw.serial_devices || [], detectedDevice ? `自动识别（${detectedDevice}）` : '自动识别（未连接电台）', current);
    if (detectedDevice && serialSel.value === 'auto') serialSel.dataset.detected = detectedDevice;
  }
  const capture = $('capture-device');
  const playback = $('playback-device');
  setSelectOptions(capture, hw.capture_devices || [], '自动识别 USB 录音设备', capture?.value);
  setSelectOptions(playback, hw.playback_devices || [], '自动识别 USB 播放设备', playback?.value);
  if (hw.recommended_capture && capture?.value === 'auto') capture.dataset.detected = hw.recommended_capture;
  if (hw.recommended_playback && playback?.value === 'auto') playback.dataset.detected = hw.recommended_playback;
}

function syncHardwareMode() {
  const serial = $('serial-driver');
  const audio = $('audio-driver');
  if (!serial || !audio) return;
  const mock = serial.value === 'mock';
  if (mock) {
    audio.innerHTML = '<option value="mock">模拟音频（自动）</option>';
    audio.value = 'mock';
    audio.disabled = true;
    for (const id of ['capture-device', 'playback-device']) {
      const el = $(id);
      if (el) { el.innerHTML = '<option value="">模拟音频（自动）</option>'; el.value = ''; el.disabled = true; }
    }
  } else {
    audio.disabled = false;
    audio.innerHTML = '<option value="malgo">真实 USB 声卡（自动识别）</option><option value="none">关闭音频</option><option value="mock" hidden>模拟音频</option>';
    if (!['malgo', 'none'].includes(audio.value)) audio.value = 'malgo';
    for (const id of ['capture-device', 'playback-device']) {
      const el = $(id);
      if (el) el.disabled = audio.value !== 'malgo';
    }
    syncHardwareSelectors();
  }
  const detected = hardwareDetected();
  const hint = $('hardwareHint');
  const message = $('hardwareMessage');
  if (hint) {
    if (mock) hint.textContent = '模拟电台模式';
    else if (detected.present) hint.textContent = `${detected.model || 'USB 电台'} · ${detected.device || '接口已检测'}`;
    else hint.textContent = '未连接电台';
  }
  if (message) {
    if (mock) message.textContent = '当前为模拟电台和模拟音频，仅用于测试；切换回真实 USB 电台后会自动检测串口和 USB 声卡。';
    else if (detected.present) message.textContent = `已检测到真实 USB 电台：${detected.device || '串口接口'}${detected.audio ? '，USB 声卡已连接' : '，尚未检测到 USB 声卡'}`;
    else message.textContent = '当前未连接真实电台。插入电台 USB 线后会自动检测；不会默认进入模拟电台。';
  }
}

$('serial-driver')?.addEventListener('change', syncHardwareMode);
$('audio-driver')?.addEventListener('change', () => {
  syncHardwareMode();
  for (const id of ['capture-device', 'playback-device']) {
    const el = $(id);
    if (el) el.disabled = $('audio-driver').value !== 'malgo';
  }
});

const esc = (v) => String(v ?? '').replace(/[&<>"']/g, c => ({'&':'&amp;','<':'&lt;','>':'&gt;','"':'&quot;',"'":'&#39;'}[c]));

async function api(path, options = {}) {
  const method = (options.method || 'GET').toUpperCase();
  const headers = Object.assign({'Accept':'application/json'}, options.headers || {});
  if (options.body !== undefined && typeof options.body !== 'string') {
    headers['Content-Type'] = 'application/json';
    options.body = JSON.stringify(options.body);
  }
  if (!['GET','HEAD','OPTIONS'].includes(method) && csrf) headers['X-CSRF-Token'] = csrf;
  const res = await fetch(path, {...options, method, headers, credentials:'same-origin'});
  let data = null;
  try { data = await res.json(); } catch (_) { data = {}; }
  if (res.status === 401) {
    showLogin();
    throw new Error(data.error || '登录已失效');
  }
  if (!res.ok || data.ok === false) throw new Error(data.error || `请求失败 (${res.status})`);
  return data;
}

function showLogin() {
  csrf = '';
  statusData = null;
  configLoaded = false;
  clearInterval(pollTimer);
  $('appView').classList.add('hidden');
  $('loginView').classList.remove('hidden');
  $('loginPane').classList.remove('hidden');
  $('setupPane').classList.add('hidden');
  const saved = sessionStorage.getItem('archGatewayConfigSaved');
  if ($('loginNotice')) {
    $('loginNotice').textContent = saved ? '网关配置已保存，服务已重启，请重新登录管理页。' : '';
    if (saved) sessionStorage.removeItem('archGatewayConfigSaved');
  }
  if ($('loginError')) $('loginError').textContent = '';
}

function showSetup() {
  csrf = '';
  statusData = null;
  configLoaded = false;
  clearInterval(pollTimer);
  $('appView').classList.add('hidden');
  $('loginView').classList.remove('hidden');
  $('loginPane').classList.add('hidden');
  $('setupPane').classList.remove('hidden');
  setTimeout(() => $('setupUser').focus(), 100);
}

function showApp(username) {
  $('loginView').classList.add('hidden');
  $('appView').classList.remove('hidden');
  $('topUser').textContent = username || 'admin';
  refreshStatus();
  loadConfig();
  clearInterval(pollTimer);
  pollTimer = setInterval(refreshStatus, 3000);
  setTimeout(checkForUpdate, 800);
}

async function loadPublicVersion() {
  try {
    const st = await api('/api/update/status');
    setVersionLabels(st.version || st.installed);
  } catch (_) {}
}

async function boot() {
  await loadPublicVersion();
  try {
    const session = await api('/api/session');
    if (session.authenticated) {
      csrf = session.csrf;
      showApp(session.username);
    } else if (session.needs_setup) {
      showSetup();
    } else {
      showLogin();
    }
  } catch (_) {
    showLogin();
  }
}

$('loginForm').addEventListener('submit', async (e) => {
  e.preventDefault();
  $('loginError').textContent = '';
  const btn = e.submitter || e.target.querySelector('button');
  btn.disabled = true;
  try {
    const r = await api('/api/login', {method:'POST', body:{username:$('loginUser').value, password:$('loginPass').value}});
    csrf = r.csrf;
    $('loginPass').value = '';
    showApp(r.username);
  } catch (err) {
    $('loginError').textContent = err.message;
  } finally { btn.disabled = false; }
});

$('setupForm').addEventListener('submit', async (e) => {
  e.preventDefault();
  $('setupError').textContent = '';
  if ($('setupPass').value !== $('setupPass2').value) {
    $('setupError').textContent = '两次输入的新密码不一致';
    return;
  }
  if (!$('setupAgree').checked) {
    $('setupError').textContent = '请先阅读并同意免责声明与安全使用条款';
    return;
  }
  const btn = e.submitter || e.target.querySelector('button[type="submit"]');
  btn.disabled = true;
  try {
    const r = await api('/api/setup', {method:'POST', body:{username:$('setupUser').value, password:$('setupPass').value}});
    csrf = r.csrf;
    history.replaceState({}, '', '/');
    showApp(r.username);
  } catch (err) {
    $('setupError').textContent = err.message;
  } finally { btn.disabled = false; }
});

function openLegal() { $('legalDialog').showModal(); }
$('openLegalSetup').addEventListener('click', openLegal);
$('openLegalFooter').addEventListener('click', openLegal);
$('legalClose').addEventListener('click', () => $('legalDialog').close());
$('legalAgree').addEventListener('click', () => $('legalDialog').close());

$('logoutBtn').addEventListener('click', async () => {
  try { await api('/api/logout', {method:'POST'}); } catch (_) {}
  showLogin();
});

function switchView(name) {
  document.querySelectorAll('.nav-item').forEach(b => b.classList.toggle('active', b.dataset.view === name));
  document.querySelectorAll('.view').forEach(v => v.classList.toggle('active', v.id === `view-${name}`));
  if (name === 'logs') refreshLogs();
  if (name === 'network') renderNetwork(statusData);
  if (name === 'wifi') renderWifi(statusData);
}
document.querySelectorAll('.nav-item').forEach(b => b.addEventListener('click', () => switchView(b.dataset.view)));

function toast(message, type = 'ok') {
  const el = $('toast');
  el.textContent = message;
  el.className = `toast show ${type}`;
  clearTimeout(el._t);
  el._t = setTimeout(() => el.classList.remove('show'), 3500);
}

function formatUptime(sec) {
  sec = Math.max(0, Number(sec) || 0);
  const d = Math.floor(sec / 86400), h = Math.floor(sec % 86400 / 3600), m = Math.floor(sec % 3600 / 60);
  return d ? `${d}天 ${h}小时` : h ? `${h}小时 ${m}分` : `${m}分钟`;
}

function formatFreq(hz) {
  hz = Number(hz) || 0;
  if (!hz) return '—';
  return `${(hz / 1000000).toFixed(6)} MHz`;
}

function formatRate(bytesPerSecond) {
  const bps = Number(bytesPerSecond || 0) * 8;
  if (bps >= 1e9) return `${(bps / 1e9).toFixed(2)} Gbit/s`;
  if (bps >= 1e6) return `${(bps / 1e6).toFixed(2)} Mbit/s`;
  if (bps >= 1e3) return `${(bps / 1e3).toFixed(1)} kbit/s`;
  return `${bps.toFixed(0)} bit/s`;
}

function stateClass(service) {
  return service === 'active' ? 'ok' : 'warn';
}

async function refreshStatus() {
  try {
    statusData = await api('/api/status');
    renderStatus(statusData);
  } catch (err) {
    if (statusData) toast(err.message, 'error');
  }
}

function renderStatus(data) {
  const s = data.system || {}, b = data.bridge || {}, ports = data.ports || {};
  const serviceOK = data.service === 'active';
  const simulation = data.serial_driver === 'mock' || data.audio_driver === 'mock';
  $('topDot').className = `status-dot ${serviceOK ? 'ok' : 'warn'}`;
  $('sideDot').className = `status-dot small ${serviceOK ? 'ok' : 'warn'}`;
  $('topState').textContent = serviceOK ? '网关在线' : `服务 ${data.service || '未知'}`;
  $('sideState').textContent = serviceOK ? '网关在线' : '服务异常';
  $('sideUptime').textContent = s.uptime_seconds ? formatUptime(s.uptime_seconds) : '-';
  $('topHost').textContent = s.hostname || 'Raspberry Pi';
  const primary = (data.network || []).flatMap(i => i.addresses || [])[0] || '-';
  $('topIP').textContent = primary;
  $('ovService').textContent = serviceOK ? 'ONLINE' : String(data.service || 'UNKNOWN').toUpperCase();
  $('ovServiceSub').textContent = `${s.hostname || ''} · ${s.model || ''}`;
  $('ovFreq').textContent = formatFreq(b.freq_hz);
  $('ovRadio').textContent = simulation ? `${b.model || 'ICOM'} · 安全模拟` : (!(data.detected_radio?.present) && !b.serial_online ? '未连接电台' : (b.radio_powered_on ? `${b.model || 'ICOM'} · 已开机` : `${b.model || 'ICOM'} · 未响应`));
  $('ovClient').textContent = b.client_connected ? (b.client_name || '已连接') : '等待连接';
  $('ovClientSub').textContent = b.client_connected ? (b.client_ip || '操作端在线') : '没有操作端';
  $('ovFPS').textContent = `${Number(b.out_fps || 0).toFixed(1)} FPS`;
  $('ovSpectrum').textContent = `${b.spectrum_mode || '—'} · 原始 ${Number(b.raw_fps || 0).toFixed(1)} FPS`;
  $('ovCPU').textContent = `${Number(s.cpu_usage_percent || 0).toFixed(0)}%`;
  $('ovCPUSub').textContent = `${Number(s.cpu_temp_c || 0).toFixed(1)} °C · 负载 ${Number(s.load1 || 0).toFixed(2)}`;
  $('ovMEM').textContent = `${Number(s.memory_percent || 0).toFixed(0)}%`;
  $('ovMEMSub').textContent = s.memory || '—';
  $('ovNetRx').textContent = formatRate(s.net_rx_bps);
  $('ovNetTx').textContent = formatRate(s.net_tx_bps);
  const detected = data.detected_radio || {};
  $('radioBadge').textContent = simulation ? '安全模拟' : (b.tx_enabled ? 'TX 已授权' : '只读模式');
  $('radioBadge').className = `badge ${b.tx_enabled ? '' : 'ok'}`;
  $('healthBadge').textContent = s.cpu_temp_c > 75 ? '温度偏高' : '正常';
  $('healthBadge').className = `badge ${s.cpu_temp_c > 75 ? '' : 'ok'}`;
  $('radioDetails').innerHTML = rows([
    ['USB 电台检测', detected.present ? (detected.model || '检测到接口 / 型号未识别') : '未插入'],
    ['识别依据', detected.device ? `${detected.device} · ${detected.vendor || 'USB'}` : (detected.message || '—')],
    ['串口', simulation ? '模拟驱动' : (b.serial_online ? '在线' : '离线')],
    ['电台', simulation ? '模拟电台数据' : (b.radio_powered_on ? '开机 / 可响应' : '未响应')],
    ['当前型号', b.model || '—'],
    ['频谱', `${b.spectrum_mode || '—'} / ${b.spectrum_interp_fps ?? 0} FPS`],
    ['接收电平', `${Number(b.rx_dbfs ?? -120).toFixed(1)} dBFS`],
    ['发射状态', b.radio_in_tx ? 'TX' : 'RX / 待机'],
  ]);
  $('healthDetails').innerHTML = rows([
    ['设备', s.model || 'Raspberry Pi'],
    ['系统', s.OS || 'Linux'],
    ['运行时间', formatUptime(s.uptime_seconds)],
    ['CPU 占用 / 温度', `${Number(s.cpu_usage_percent || 0).toFixed(0)}% / ${s.cpu_temp_c ? Number(s.cpu_temp_c).toFixed(1) + ' °C' : '—'}`],
    ['负载 / 进程', `${Number(s.load1 || 0).toFixed(2)} / ${s.processes || 0}`],
    ['内存 / 磁盘', `${Number(s.memory_percent || 0).toFixed(0)}% ${s.memory || '—'} / ${Number(s.disk_percent || 0).toFixed(0)}% ${s.disk || '—'}`],
    ['网络速率', `↓ ${formatRate(s.net_rx_bps)} · ↑ ${formatRate(s.net_tx_bps)}`],
  ]);
  const devices = data.devices || [];
  $('deviceCount').textContent = `${devices.length} 个设备`;
  $('deviceList').innerHTML = devices.length ? devices.map(d => `<div class="device-card"><b>${esc(d.name)}</b><span>${esc(d.kind)} · ${esc(d.detail)}</span></div>`).join('') : '<div class="muted tiny">未检测到 USB 串口或音频设备。</div>';
  renderNetwork(data);
  renderWifi(data);
  syncHardwareSelectors();
  syncHardwareMode();
  $('hostnameInput').value = s.hostname || '';
  setVersionLabels(data.app_version);
  $('healthBadge').className = `badge ${Number(s.cpu_temp_c || 0) > 75 ? '' : 'ok'}`;
  $('radioBadge').className = `badge ${b.tx_enabled ? '' : 'ok'}`;
  const selectedModel = $('emulated-model')?.value;
  if (detected.model && selectedModel && detected.model !== selectedModel && $('modelHintText')) {
    $('modelHintText').textContent = `检测到 ${detected.model}，当前配置为 ${selectedModel}。请核对电台型号，避免使用错误的 CI-V 参数。`;
    const applyBtn = $('applyDetectedModel');
    if (applyBtn && RADIO_PROFILES[detected.model]) {
      applyBtn.dataset.model = detected.model;
      applyBtn.classList.remove('hidden');
    }
  } else {
    $('applyDetectedModel')?.classList.add('hidden');
  }
}

function rows(items) {
  return items.map(([k,v]) => `<div class="data-row"><span>${esc(k)}</span><strong>${esc(v)}</strong></div>`).join('');
}

function renderNetwork(data) {
  if (!data) return;
  const list = data.network || [];
  $('interfaceList').innerHTML = list.length ? list.map(i => `<div class="interface-card"><div class="interface-top"><b>${esc(i.name)}</b><span>${esc(i.type === 'wifi' ? 'WIFI' : 'WIRED')}</span></div><div class="interface-address">${esc((i.addresses || []).join(' · ') || '未分配 IP')}</div><div class="interface-meta"><span>${esc(i.connection || i.state || '未连接')}</span><span>网关 ${esc(i.gateway || '—')}</span><span>${esc(i.mac || '')}</span></div></div>`).join('') : '<div class="muted tiny">没有可编辑的网络接口。</div>';
  const sel = $('netInterface');
  const previous = sel.value;
  sel.innerHTML = list.map(i => `<option value="${esc(i.name)}">${esc(i.name)} · ${esc(i.connection || i.type)}</option>`).join('');
  if (previous && list.some(i => i.name === previous)) sel.value = previous;
  fillNetworkForm();
}

function fillNetworkForm() {
  if (!statusData) return;
  const iface = (statusData.network || []).find(i => i.name === $('netInterface').value) || (statusData.network || [])[0];
  if (!iface) return;
  $('netAddress').value = (iface.addresses || []).find(a => a.includes('.'))?.split('/')[0] || '';
  $('netPrefix').value = (iface.addresses || []).find(a => a.includes('.'))?.split('/')[1] || '24';
  $('netGateway').value = iface.gateway || '';
  $('netDNS').value = (iface.dns || []).join(', ');
}

function renderWifi(data) {
  if (!data) return;
  const wifi = (data.network || []).find(i => i.type === 'wifi');
  $('wifiCurrent').innerHTML = rows([
    ['接口', wifi?.name || 'wlan0'],
    ['连接', wifi?.connection || '未连接'],
    ['地址', (wifi?.addresses || []).join(' · ') || '—'],
    ['网关', wifi?.gateway || '—'],
  ]);
  const nets = data.wifi || [];
  $('wifiCount').textContent = `${nets.length} 个`;
  $('wifiList').innerHTML = nets.length ? nets.map(n => `<div class="wifi-card"><div><b>${esc(n.ssid)}</b><small>${esc(n.security || '开放网络')}</small></div><div class="signal">${Number(n.signal || 0)}%</div><button class="btn ghost" data-ssid="${esc(n.ssid)}" data-secure="${n.security && n.security !== '--' ? '1' : '0'}">连接</button></div>`).join('') : '<div class="muted tiny">未扫描到网络。</div>';
  document.querySelectorAll('[data-ssid]').forEach(b => b.addEventListener('click', () => openWifiDialog(b.dataset.ssid, b.dataset.secure === '1')));
}

async function loadConfig(force = false) {
  if (configLoaded && !force) return;
  try {
    const c = await api('/api/config');
    fillGatewayForm(c);
    configLoaded = true;
  } catch (err) { toast(err.message, 'error'); }
}

function fillGatewayForm(c) {
  const map = {
    'bridge-bind':'bind_addr','control-port':'control_port','serial-port':'serial_port','audio-port':'audio_port',
    'auth-username':'auth_username','auth-password':'auth_password','emulated-model':'emulated_model','emulated-civ':'emulated_civ_addr',
    'real-civ':'real_civ_addr','mac-address':'mac_address','connection-type':'connection_type','baud-rate':'baud_rate',
    'spectrum-mode':'spectrum_mode','spectrum-fps':'spectrum_interp_fps','serial-driver':'serial_driver',
    'serial-device':'serial_device','serial-baud':'serial_baud_rate','reconnect-ms':'reconnect_interval_ms',
    'audio-driver':'audio_driver','capture-device':'capture_device','playback-device':'playback_device',
    'jitter-ms':'jitter_buffer_ms','log-level':'log_level'
  };
  syncHardwareSelectors();
  Object.entries(map).forEach(([id,key]) => { if ($(id) && c[key] !== undefined) $(id).value = c[key]; });
  $('enable-mk2-shim').checked = !!c.enable_mk2_shim;
  $('tx-enabled').checked = !!c.tx_enabled;
  $('confirm-tx').checked = false;
  if (!$('emulated-model').value && c.emulated_model) $('emulated-model').value = c.emulated_model;
  syncHardwareMode();
  applyRadioProfile(true);
}

function gatewayPayload() {
  return {
    bind_addr:$('bridge-bind').value, control_port:Number($('control-port').value), serial_port:Number($('serial-port').value), audio_port:Number($('audio-port').value),
    auth_username:$('auth-username').value, auth_password:$('auth-password').value,
    emulated_model:$('emulated-model').value, emulated_civ_addr:$('emulated-civ').value, real_civ_addr:$('real-civ').value,
    mac_address:$('mac-address').value, connection_type:$('connection-type').value, baud_rate:Number($('baud-rate').value),
    enable_mk2_shim:$('enable-mk2-shim').checked, spectrum_mode:$('spectrum-mode').value, spectrum_interp_fps:Number($('spectrum-fps').value),
    tx_enabled:$('tx-enabled').checked, confirm_tx:$('confirm-tx').checked,
    serial_driver:$('serial-driver').value, serial_device:$('serial-device').value, serial_baud_rate:Number($('serial-baud').value),
    reconnect_interval_ms:Number($('reconnect-ms').value), audio_driver:$('audio-driver').value, capture_device:$('capture-device').value,
    playback_device:$('playback-device').value, jitter_buffer_ms:Number($('jitter-ms').value), log_level:$('log-level').value
  };
}

$('gatewayForm').addEventListener('submit', async (e) => {
  e.preventDefault();
  const btn = e.submitter || e.target.querySelector('button[type=submit]');
  if ($('tx-enabled').checked && !$('confirm-tx').checked) {
    toast('开启发射前必须勾选安全确认。', 'error');
    return;
  }
  btn.disabled = true;
  try {
    const r = await api('/api/config', {method:'PUT', body:gatewayPayload()});
    sessionStorage.setItem('archGatewayConfigSaved', '1');
    toast(r.message || '配置已保存');
    $('saveHint').textContent = '配置已保存，服务重启中…';
    setTimeout(() => location.reload(), 3000);
  } catch (err) { toast(err.message, 'error'); }
  finally { btn.disabled = false; }
});

$('networkForm').addEventListener('submit', async (e) => {
  e.preventDefault();
  try {
    const r = await api('/api/network/apply', {method:'POST', body:{
      interface:$('netInterface').value, method:$('netMethod').value, address:$('netAddress').value,
      prefix:Number($('netPrefix').value), gateway:$('netGateway').value,
      dns:$('netDNS').value.split(',').map(x => x.trim()).filter(Boolean)
    }});
    toast(r.message || '网络配置已应用');
  } catch (err) { toast(err.message, 'error'); }
});

$('scanBtn').addEventListener('click', async () => {
  try {
    const r = await api('/api/wifi/scan', {method:'POST'});
    statusData = statusData || {};
    statusData.wifi = r.networks || [];
    renderWifi(statusData);
    toast(`发现 ${r.networks?.length || 0} 个 WiFi`);
  } catch (err) { toast(err.message, 'error'); }
});

function openWifiDialog(ssid, secure) {
  $('wifiSSID').value = ssid;
  $('wifiPassword').value = '';
  $('wifiDialogTitle').textContent = secure ? `连接 ${ssid}` : `连接开放网络 ${ssid}`;
  $('wifiPassword').disabled = !secure;
  $('wifiDialog').showModal();
}

$('wifiForm').addEventListener('submit', async (e) => {
  e.preventDefault();
  if (e.submitter && e.submitter.value === 'cancel') { $('wifiDialog').close(); return; }
  try {
    const r = await api('/api/wifi/connect', {method:'POST', body:{ssid:$('wifiSSID').value, password:$('wifiPassword').value}});
    $('wifiDialog').close();
    toast(r.message || '正在连接 WiFi');
    setTimeout(refreshStatus, 3000);
  } catch (err) { toast(err.message, 'error'); }
});

$('refreshBtn').addEventListener('click', refreshStatus);
$('refreshNetBtn').addEventListener('click', refreshStatus);
$('netInterface').addEventListener('change', fillNetworkForm);
$('emulated-model').addEventListener('change', () => applyRadioProfile(false));
$('applyDetectedModel').addEventListener('click', () => {
  const model = $('applyDetectedModel').dataset.model;
  if (model && RADIO_PROFILES[model]) {
    $('emulated-model').value = model;
    applyRadioProfile(false);
    toast(`已应用检测到的型号 ${model}`);
  }
});
$('netMethod').addEventListener('change', () => {
  const on = $('netMethod').value === 'static';
  ['netAddress','netPrefix','netGateway','netDNS'].forEach(id => $(id).disabled = !on);
});

$('passwordForm').addEventListener('submit', async (e) => {
  e.preventDefault();
  if ($('newPassword').value !== $('confirmPassword').value) {
    toast('两次输入的新密码不一致', 'error');
    return;
  }
  const btn = e.submitter || e.target.querySelector('button[type="submit"]');
  btn.disabled = true;
  try {
    const r = await api('/api/system/password', {method:'POST', body:{
      current_password:$('currentPassword').value,
      new_password:$('newPassword').value,
      confirm_password:$('confirmPassword').value
    }});
    if (r.csrf) csrf = r.csrf;
    toast(r.message || '登录密码已修改');
    $('currentPassword').value = '';
    $('newPassword').value = '';
    $('confirmPassword').value = '';
  } catch (err) { toast(err.message, 'error'); }
  finally { btn.disabled = false; }
});

$('hostnameForm').addEventListener('submit', async (e) => {
  e.preventDefault();
  try {
    const r = await api('/api/system/hostname', {method:'POST', body:{hostname:$('hostnameInput').value}});
    toast(r.message || '主机名已更新');
    setTimeout(refreshStatus, 1200);
  } catch (err) { toast(err.message, 'error'); }
});

$('restartServiceBtn').addEventListener('click', async () => {
  if (!confirm('确定重启 ICOM 网关服务吗？正在使用的远程会话会短暂中断。')) return;
  try { const r = await api('/api/system/restart', {method:'POST'}); toast(r.message); } catch (err) { toast(err.message, 'error'); }
});
$('rebootBtn').addEventListener('click', async () => {
  if (!confirm('确定重启整台树莓派吗？所有远程连接都会断开。')) return;
  try { const r = await api('/api/system/reboot', {method:'POST'}); toast(r.message); } catch (err) { toast(err.message, 'error'); }
});
$('powerOnBtn').addEventListener('click', async () => {
  if (!confirm(`向 ${currentRadioLabel()} 发送开机指令？`)) return;
  try { const r = await api('/api/system/power/on', {method:'POST'}); toast(r.message); } catch (err) { toast(err.message, 'error'); }
});
$('powerOffBtn').addEventListener('click', async () => {
  if (!confirm(`向 ${currentRadioLabel()} 发送关机指令？`)) return;
  try { const r = await api('/api/system/power/off', {method:'POST'}); toast(r.message); } catch (err) { toast(err.message, 'error'); }
});

async function refreshLogs() {
  try {
    const unit = $('logUnit').value;
    $('logOutput').textContent = '正在读取日志…';
    const r = await api(`/api/logs?unit=${encodeURIComponent(unit)}&lines=200`);
    $('logOutput').textContent = r.text || '没有日志。';
    $('logOutput').scrollTop = $('logOutput').scrollHeight;
  } catch (err) {
    $('logOutput').textContent = err.message;
  }
}
$('refreshLogsBtn').addEventListener('click', refreshLogs);
$('logUnit').addEventListener('change', refreshLogs);

let currentUpdateInfo = null;
let updateInProgress = false;
let updatePollTimer = null;
let updateDismissedVersion = '';
const activeUpdateStatuses = new Set(['running', 'downloading', 'verifying', 'extracting', 'installing', 'restarting']);
const updateStages = {
  downloading: [22, '正在下载更新包…'],
  verifying: [45, '正在校验 SHA-256…'],
  extracting: [60, '正在解压安装包…'],
  installing: [78, '正在安装并重启网关服务…'],
  restarting: [88, '正在重启网关服务…'],
  success: [100, '更新完成，正在重新加载页面…'],
  failed: [0, '更新失败'],
  running: [18, '正在准备更新…'],
  idle: [12, '等待更新任务启动…'],
};

function setVersionLabels(version) {
  const label = version ? `v${version}` : 'v—';
  for (const id of ['topVersion', 'loginVersion', 'aboutVersion']) {
    const el = $(id);
    if (el) el.textContent = label;
  }
}

async function checkForUpdate(silent = true) {
  if (updateInProgress) return;
  try {
    const info = await api('/api/update/check');
    currentUpdateInfo = info;
    setVersionLabels(info.current);
    if (info.update_available) {
      const running = await api('/api/update/status').catch(() => null);
      if (running && activeUpdateStatuses.has(String(running.status || ''))) {
        updateInProgress = true;
        showUpdateDialog(info, true);
        const stage = updateStages[running.status] || [50, `正在更新：${running.status}`];
        setUpdateProgress(stage[0], stage[1]);
        startUpdateStatusPolling();
        return;
      }
    }
    if (info.update_available && info.latest !== updateDismissedVersion) {
      showUpdateDialog(info);
    } else if (!silent && !info.update_available) {
      toast(`当前已是最新版本 v${info.current || ''}`);
    }
  } catch (err) {
    if (!silent) toast(err.message, 'error');
  }
}

function showUpdateDialog(info, applying = false) {
  $('updateVersion').textContent = `v${info.latest}`;
  $('updateMeta').textContent = `当前 v${info.current} → 最新 v${info.latest}${info.size ? ' · ' + (info.size / 1024 / 1024).toFixed(1) + ' MB' : ''}`;
  $('updateNotes').textContent = info.notes || '本次更新没有附加说明。';
  if (!applying) {
    $('updateProgress').classList.add('hidden');
    $('updateProgressBar').style.width = '0%';
    $('updateProgressPct').textContent = '0%';
  }
  $('updateNow').disabled = applying;
  $('updateLater').disabled = applying;
  $('updateLaterX').disabled = applying;
  const dialog = $('updateDialog');
  if (!dialog.open) dialog.showModal();
}

function setUpdateProgress(percent, text) {
  const pct = Math.max(0, Math.min(100, Number(percent) || 0));
  $('updateProgress').classList.remove('hidden');
  $('updateProgressBar').style.width = `${pct}%`;
  $('updateProgressPct').textContent = `${pct}%`;
  if (text) $('updateProgressText').textContent = text;
}

function updateFailed(message) {
  updateInProgress = false;
  clearInterval(updatePollTimer);
  updatePollTimer = null;
  setUpdateProgress(0, `更新失败：${message}`);
  $('updateNow').disabled = false;
  $('updateLater').disabled = false;
  $('updateLaterX').disabled = false;
}

function startUpdateStatusPolling() {
  clearInterval(updatePollTimer);
  let offlineTicks = 0;
  updatePollTimer = setInterval(async () => {
    try {
      const st = await api('/api/update/status');
      offlineTicks = 0;
      const status = String(st.status || 'running');
      const stage = updateStages[status] || [50, `正在更新：${status}`];
      const progressText = status === 'failed' && st.message ? `更新失败：${st.message}` : stage[1];
      setUpdateProgress(stage[0], progressText);
      if (status === 'success') {
        clearInterval(updatePollTimer);
        updatePollTimer = null;
        setVersionLabels(st.installed || currentUpdateInfo?.latest);
        setTimeout(() => location.reload(), 1400);
      } else if (status === 'failed') {
        updateFailed(st.message || '后台更新未完成');
      }
    } catch (_) {
      offlineTicks++;
      setUpdateProgress(85, '网关正在安装或重启，连接暂时中断，继续等待…');
      if (offlineTicks >= 120) updateFailed('等待网关恢复超时，请手动刷新页面');
    }
  }, 1000);
}

$('updateLater').addEventListener('click', () => {
  if (updateInProgress) return;
  updateDismissedVersion = currentUpdateInfo?.latest || '';
  $('updateDialog').close();
});
$('updateLaterX').addEventListener('click', () => {
  if (updateInProgress) return;
  updateDismissedVersion = currentUpdateInfo?.latest || '';
  $('updateDialog').close();
});
$('updateNow').addEventListener('click', async () => {
  if (!currentUpdateInfo || !currentUpdateInfo.update_available || updateInProgress) return;
  updateInProgress = true;
  $('updateNow').disabled = true;
  $('updateLater').disabled = true;
  $('updateLaterX').disabled = true;
  setUpdateProgress(8, '正在启动后台更新…');
  try {
    await api('/api/update/apply', {method:'POST', body:{}});
    startUpdateStatusPolling();
  } catch (err) {
    updateFailed(err.message);
  }
});
$('checkUpdateBtn').addEventListener('click', () => {
  updateDismissedVersion = '';
  checkForUpdate(false);
});
$('openLegalAbout').addEventListener('click', openLegal);

boot();




