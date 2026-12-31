(function () {
  'use strict';

  var STATUS_POLL_MS = 10000;
  var FUSE_POLL_MS = 30000;
  var QUOTA_TTL_MS = 300000;

  var state = {
    tab: 'overview',
    loggedIn: false,
    familyEnabled: false,
    path: '',
    items: [],
    selected: {},
    status: null,
    fileRoot: '',
    fileReadOnly: false,
    fuseDefault: '',
    quotaAt: 0,
    pendingSettings: false // 设置提交中：此时跳过轮询状态覆盖，避免 UI 回退
  };

  function $(s, root) { return (root || document).querySelector(s); }
  function $$(s, root) { return Array.prototype.slice.call((root || document).querySelectorAll(s)); }

  function esc(s) {
    return String(s == null ? '' : s).replace(/[&<>"']/g, function (c) {
      return { '&': '&amp;', '<': '&lt;', '>': '&gt;', '"': '&quot;', "'": '&#39;' }[c];
    });
  }

  function colorLogText(s) {
    return esc(s).replace(/(结果=)(成功|失败)/g, function (all, prefix, word) {
      var cls = word === '成功' ? 'log-ok' : 'log-fail';
      return prefix + '<span class="' + cls + '">' + word + '</span>';
    });
  }

  function fmtSize(n) {
    n = Number(n);
    if (!isFinite(n) || n < 0) return '—';
    var u = ['B', 'KB', 'MB', 'GB', 'TB', 'PB'], i = 0;
    while (n >= 1024 && i < u.length - 1) { n /= 1024; i++; }
    var v = i === 0 ? String(n) : (n >= 100 ? n.toFixed(0) : n >= 10 ? n.toFixed(1) : n.toFixed(2));
    return v + ' ' + u[i];
  }

  function fmtTime(s) {
    if (!s) return '—';
    return String(s).replace('T', ' ').slice(0, 19);
  }

  function fmtDur(sec) {
    sec = Number(sec) || 0;
    var d = Math.floor(sec / 86400), h = Math.floor(sec % 86400 / 3600),
        m = Math.floor(sec % 3600 / 60), s = sec % 60;
    if (d > 0) return d + ' 天 ' + h + ' 小时';
    if (h > 0) return h + ' 小时 ' + m + ' 分';
    if (m > 0) return m + ' 分 ' + s + ' 秒';
    return s + ' 秒';
  }

  var toastTimer = null;
  function toast(msg, bad) {
    var t = $('#toast');
    t.textContent = msg;
    t.className = 'toast show' + (bad ? ' bad' : '');
    clearTimeout(toastTimer);
    toastTimer = setTimeout(function () { t.className = 'toast'; }, 3200);
  }

  function api(url, opt) {
    opt = opt || {};
    var headers = Object.assign({ 'X-Requested-With': 'tianyi-admin' }, opt.headers || {});
    return fetch(url, Object.assign({}, opt, { headers: headers })).then(function (r) {
      return r.text().then(function (text) {
        var j = null;
        try { j = JSON.parse(text); } catch (e) { /* ignore */ }
        if (!j) throw new Error('HTTP ' + r.status + ' ' + text.slice(0, 120));
        if (!j.ok) throw new Error(j.error || ('HTTP ' + r.status));
        return j.data;
      });
    });
  }

  function post(url, body) {
    return api(url, {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify(body || {})
    });
  }

  // ---- 标签页 ----
  function switchTab(name) {
    state.tab = name;
    $$('.tab').forEach(function (b) { b.classList.toggle('active', b.dataset.tab === name); });
    $$('.tab-panel').forEach(function (p) { p.hidden = p.id !== 'tab-' + name; });
    if (name === 'overview' && state.loggedIn) loadQuota();
    if (name === 'files') { if (state.loggedIn) loadList(); loadFuse(); }
    if (name === 'settings') { loadSettings(); checkUpdate(false); }
    if (name === 'logs') loadLogs();
  }
  $$('.tab').forEach(function (b) {
    b.addEventListener('click', function () { switchTab(b.dataset.tab); });
  });

  // ---- 状态 ----
  function setPill(text, cls) {
    var p = $('#pill');
    p.textContent = text;
    p.className = 'pill' + (cls ? ' ' + cls : '');
  }

  function applyFamilyVisibility() {
    var enabled = !!state.familyEnabled;
    var toggle = $('#setFamilyEnabled');
    if (toggle) toggle.checked = enabled;
    $$('.family-only').forEach(function (e) { e.hidden = !enabled; });
  }

  function applyStatus(d) {
    state.status = d;
    if (!state.pendingSettings) {
      state.familyEnabled = !!d.family_enabled;
      applyFamilyVisibility();
      state.fileReadOnly = !!d.file_root_read_only;
      applyReadOnlyState();
      var ftBox = $('#setFamilyTransfer');
      if (ftBox) ftBox.checked = !!d.family_transfer;
    }
    state.loggedIn = !!d.logged_in;
    state.fileRoot = String(d.file_root || '').replace(/^\/+|\/+$/g, '');
    $('#loginCard').hidden = state.loggedIn;
    $('#accountCard').hidden = !state.loggedIn;

    if (state.loggedIn) {
      setPill('已登录', 'ok');
      var name = d.nick_name || d.login_name || '天翼云用户';
      $('#accName').textContent = name;
      $('#accAvatar').textContent = name.slice(0, 1);
      $('#accLogin').textContent = (d.login_name || d.user_id || '') + (d.login_type === 'qrcode' ? ' · 扫码登录' : d.login_type === 'password' ? ' · 密码登录' : '');
      $('#accType').textContent = '已登录';
      if (state.tab === 'overview' && (!state.quotaAt || Date.now() - state.quotaAt > QUOTA_TTL_MS)) loadQuota();
    } else {
      updateQR(d);
      if (d.status === 'waiting') setPill('等待扫码', 'warn');
      else if (d.status === 'error') setPill('登录异常', 'bad');
      else setPill('未登录', '');
    }

    var securityNotice = $('#securityNotice');
    if (securityNotice) {
      var unprotected = [];
      if (d.admin_locked === false) unprotected.push('管理端未设置密码');
      if (!d.webdav_user) unprotected.push('WebDAV 未启用认证');
      securityNotice.hidden = unprotected.length === 0;
      securityNotice.textContent = '安全提醒：' + unprotected.join('、') + '。请仅在可信内网使用，并尽快在设置页启用认证。';
    }
    $('#davState').textContent = d.webdav_enabled === false ? '已关闭' : '运行中';
    $('#davState').style.color = d.webdav_enabled === false ? 'var(--danger)' : '';
    updateDavPort(d.dav_port);
    $('#davUser').textContent = d.webdav_user ? d.webdav_user : '未启用认证（任何人可访问）';
    $('#verText').textContent = (d.version || 'dev') + ' · 已运行 ' + fmtDur(d.uptime);
    updateRootChip();
  }

  function loadStatus() {
    return api('/_admin/api/status').then(applyStatus).catch(function (e) {
      setPill('连接失败', 'bad');
    });
  }

  function updateQR(d) {
    var img = $('#qrImg'), ph = $('#qrPlaceholder'), hint = $('#qrHint');
    if (d.status === 'waiting' && d.has_qr) {
      img.hidden = false; ph.hidden = true;
      var src = '/_admin/api/qr.png?t=' + (d.qr_ts || Date.now());
      if (img.getAttribute('src') !== src) img.src = src;
      hint.textContent = '请用「天翼云盘」App 扫码，并在手机上确认登录';
      $('#btnQR').textContent = '重新获取二维码';
    } else if (d.status === 'waiting') {
      img.hidden = true; ph.hidden = false;
      ph.textContent = '正在获取二维码…';
      hint.textContent = '正在与天翼云服务器通信，请稍候';
    } else if (d.status === 'error') {
      img.hidden = true; ph.hidden = false;
      ph.textContent = '获取二维码失败';
      hint.textContent = '可以重试，或改用账号密码 / Token 登录';
      if (d.error) showLoginMsg(d.error, true);
    } else {
      img.hidden = true; ph.hidden = false;
      ph.textContent = '点击下方按钮获取二维码';
      hint.textContent = '使用「天翼云盘」App 扫描二维码，并在手机上确认登录';
    }
  }

  function showLoginMsg(msg, bad) {
    var el = $('#loginMsg');
    if (!msg) { el.hidden = true; el.textContent = ''; return; }
    el.hidden = false;
    el.className = 'notice' + (bad ? '' : ' ok');
    el.textContent = msg;
  }

  function applyQuota(el, barEl, u) {
    if (!u || !u.total) { el.textContent = '—'; barEl.style.width = '0'; return; }
    var pct = Math.min(100, u.used / u.total * 100);
    el.textContent = fmtSize(u.used) + ' / ' + fmtSize(u.total) + '（剩余 ' + fmtSize(u.free) + '）';
    barEl.style.width = pct.toFixed(1) + '%';
    barEl.className = pct > 90 ? 'bad' : '';
  }

  function loadQuota() {
    api('/_admin/api/quota').then(function (d) {
      state.quotaAt = Date.now();
      applyQuota($('#quotaText'), $('#quotaBar'), d.personal || { total: d.total, used: d.used, free: d.free });
      if (state.familyEnabled) applyQuota($('#famQuotaText'), $('#famQuotaBar'), d.family);
    }).catch(function () {
      $('#quotaText').textContent = '读取失败';
      if (state.familyEnabled) $('#famQuotaText').textContent = '读取失败';
    });
  }

  // ---- 登录方式 ----
  $$('.seg-btn').forEach(function (b) {
    b.addEventListener('click', function () {
      $$('.seg-btn').forEach(function (x) { x.classList.toggle('active', x === b); });
      ['qr', 'pwd', 'sms'].forEach(function (m) {
        $('#method-' + m).hidden = m !== b.dataset.method;
      });
      $('#devLockBox').hidden = true;
      showLoginMsg('');
    });
  });

  $('#btnQR').addEventListener('click', function () {
    var btn = this;
    btn.disabled = true;
    showLoginMsg('');
    post('/_admin/api/login/qr').then(function () {
      setTimeout(loadStatus, 400);
    }).catch(function (e) {
      showLoginMsg(e.message, true);
    }).then(function () { btn.disabled = false; });
  });

  $('#method-pwd').addEventListener('submit', function (ev) {
    ev.preventDefault();
    submitPasswordLogin();
  });

  function submitPasswordLogin() {
    var btn = $('#btnPwd');
    btn.disabled = true;
    showLoginMsg('');
    post('/_admin/api/login/password', {
      username: $('#pwdUser').value,
      password: $('#pwdPass').value,
      vcode: $('#pwdCode').value
    }).then(function (d) {
      if (d && d.device_lock) { showDevLock(d.device_lock); return; }
      if (d && d.need_captcha) {
        showLoginMsg('需要先完成图形验证码', true);
        openCaptcha(function () { submitPasswordLogin(); });
        return;
      }
      showLoginMsg(d.msg || '登录成功');
      state.quotaAt = 0;
      loadStatus();
      toast('登录成功');
    }).catch(function (e) {
      showLoginMsg(e.message, true);
    }).then(function () { btn.disabled = false; });
  }

  // ---- 设备锁二次验证 ----
  function showDevLock(lock) {
    var box = $('#devLockBox');
    box.hidden = false;
    var isSms = lock.type !== 'password';
    $('#devLockSmsArea').hidden = !isSms;
    $('#devLockPwdArea').hidden = isSms;
    $('#devLockHint').textContent = isSms
      ? '为保障账号安全，已触发设备锁验证：请验证绑定手机（' + (lock.show_name || '绑定手机号') + '）的短信后继续登录。'
      : '为保障账号安全，当前设备需要密码二次验证：请重新输入登录密码确认。';
    showLoginMsg('', false);
  }

  function bindCountdown(btn, sec) {
    var left = sec;
    btn.disabled = true;
    var label = btn.textContent;
    var timer = setInterval(function () {
      left--;
      if (left <= 0) {
        clearInterval(timer);
        btn.disabled = false;
        btn.textContent = label;
      } else {
        btn.textContent = label.slice(0, 5) + '(' + left + 's)';
      }
    }, 1000);
    btn.textContent = label.slice(0, 5) + '(' + left + 's)';
  }

  $('#btnDevLockSend').addEventListener('click', function () {
    var btn = this;
    btn.disabled = true;
    post('/_admin/api/devicelock/sms/send').then(function (d) {
      toast(d.msg || '验证码已发送');
      bindCountdown(btn, 60);
    }).catch(function (e) {
      toast(e.message, true);
      btn.disabled = false;
    });
  });

  $('#btnDevLockSubmit').addEventListener('click', function () {
    var btn = this;
    btn.disabled = true;
    post('/_admin/api/devicelock/sms/submit', { code: $('#devLockCode').value }).then(function (d) {
      $('#devLockBox').hidden = true;
      showLoginMsg(d.msg || '登录成功');
      state.quotaAt = 0;
      loadStatus();
      toast('登录成功');
    }).catch(function (e) {
      showLoginMsg(e.message, true);
    }).then(function () { btn.disabled = false; });
  });

  $('#btnDevLockPwdSubmit').addEventListener('click', function () {
    var btn = this;
    btn.disabled = true;
    post('/_admin/api/devicelock/password', { password: $('#devLockPass').value }).then(function (d) {
      $('#devLockBox').hidden = true;
      showLoginMsg(d.msg || '登录成功');
      state.quotaAt = 0;
      loadStatus();
      toast('登录成功');
    }).catch(function (e) {
      showLoginMsg(e.message, true);
    }).then(function () { btn.disabled = false; });
  });

  // ---- 短信登录 ----
  // 发送短信完整流程：prepare（判定是否需要滑块验证）→ 需要则先过验证码 → send
  function sendSmsCode(phone, btn) {
    return post('/_admin/api/login/sms/prepare', { phone: phone }).then(function (d) {
      if (d && d.need_captcha) {
        openCaptcha(function () { return doSmsSend(phone, btn); }, function () { btn.disabled = false; });
        return;
      }
      return doSmsSend(phone, btn);
    });
  }

  function doSmsSend(phone, btn) {
    return post('/_admin/api/login/sms/send', { phone: phone }).then(function (d) {
      if (d && d.need_captcha) {
        openCaptcha(function () { return doSmsSend(phone, btn); }, function () { btn.disabled = false; });
        return;
      }
      toast(d.msg || '验证码已发送，请查收短信');
      bindCountdown(btn, 60);
    }).catch(function (e) {
      if (e && /图形验证码/.test(e.message)) {
        openCaptcha(function () { return doSmsSend(phone, btn); }, function () { btn.disabled = false; });
        return;
      }
      showLoginMsg(e.message, true);
      btn.disabled = false;
    });
  }

  $('#btnSmsSend').addEventListener('click', function () {
    var btn = this;
    var phone = $('#smsPhone').value.trim();
    if (!/^1[3-9]\d{9}$/.test(phone)) {
      showLoginMsg('请输入正确的 11 位手机号', true);
      return;
    }
    btn.disabled = true;
    showLoginMsg('');
    sendSmsCode(phone, btn).catch(function (e) {
      showLoginMsg(e.message, true);
      btn.disabled = false;
    });
  });

  $('#method-sms').addEventListener('submit', function (ev) {
    ev.preventDefault();
    var btn = $('#btnSmsLogin');
    var phone = $('#smsPhone').value.trim();
    var code = $('#smsCode').value.trim();
    if (!/^1[3-9]\d{9}$/.test(phone)) { showLoginMsg('请输入正确的 11 位手机号', true); return; }
    if (!code) { showLoginMsg('请输入短信验证码', true); return; }
    btn.disabled = true;
    showLoginMsg('');
    post('/_admin/api/login/sms/submit', { phone: phone, code: code }).then(function (d) {
      showLoginMsg(d.msg || '登录成功');
      state.quotaAt = 0;
      loadStatus();
      toast('登录成功');
    }).catch(function (e) {
      showLoginMsg(e.message, true);
    }).then(function () { btn.disabled = false; });
  });

  // ---- 滑块图形验证码弹窗 ----
  var captchaCB = null;     // 验证成功后的回调
  var captchaCancel = null; // 用户关闭弹窗未完成验证时的回调（如恢复按钮状态）
  var cap = { type: 1, tracking: false, startX: 0, curX: 0, curY: 0, startAt: 0, lastSampleAt: 0, lastX: 0, moved: 0, samples: [], taps: [] };

  function openCaptcha(onVerified, onCancel) {
    captchaCB = onVerified || null;
    captchaCancel = onCancel || null;
    $('#captchaModal').hidden = false;
    $('#captchaErr').textContent = '';
    loadCaptcha();
  }

  // success=true 表示验证已通过（不触发取消回调）
  function closeCaptcha(success) {
    $('#captchaModal').hidden = true;
    if (!success && captchaCancel) captchaCancel();
    captchaCB = null;
    captchaCancel = null;
  }

  function loadCaptcha() {
    $('#captchaState').textContent = '正在加载验证码…';
    $('#captchaDone').disabled = true;
    cap.curX = 0;
    cap.curY = 0;
    api('/_admin/api/login/captcha').then(function (ch) {
      cap.type = ch.type || 1;
      cap.samples = [];
      cap.taps = [];
      cap.moved = 0;
      cap.lastX = 0;
      movePiece(0);
      $('#captchaBg').src = ch.bg;
      $('#captchaHint').textContent = ch.instruction || (cap.type === 1 ? '向右拖动滑块，完成拼图' : '请按顺序点击图中文字');
      var piece = $('#captchaPiece');
      if (cap.type === 1 && ch.piece) {
        piece.src = ch.piece;
        piece.style.display = 'block';
        piece.style.left = '0px';
      } else {
        piece.style.display = 'none';
      }
      $('#captchaState').textContent = '';
    }).catch(function (e) {
      $('#captchaState').textContent = '加载失败：' + e.message;
    });
  }

  function stagePoint(ev) {
    var rect = $('#captchaBg').getBoundingClientRect();
    var scale = rect.width ? rect.width / 310 : 1;
    return {
      x: Math.max(0, Math.min(310, (ev.clientX - rect.left) / scale)),
      y: Math.max(0, Math.min(1000, (ev.clientY - rect.top) / scale))
    };
  }

  var stage = $('#captchaStage');
  // 原生图片拖拽会抢占指针事件（拖了没反应的根因）：
  // 图片已设 pointer-events:none + draggable=false，这里再兜一层 dragstart 拦截
  stage.addEventListener('dragstart', function (ev) { ev.preventDefault(); });

  // 同步滑块手柄与拼图块位置
  function movePiece(offset) {
    $('#captchaPiece').style.left = offset + 'px';
    var handle = $('#captchaHandle');
    var maxLeft = Math.max(0, 310 - handle.offsetWidth);
    handle.style.left = Math.min(offset, maxLeft) + 'px';
  }

  stage.addEventListener('pointerdown', function (ev) {
    if (cap.type === 2) {
      // 文字点选：每次点击记录一个坐标，点满 3 个自动提交
      var p = stagePoint(ev);
      cap.taps.push(p);
      if (cap.taps.length >= 3) finishCaptcha();
      return;
    }
    ev.preventDefault();
    cap.tracking = true;
    var p2 = stagePoint(ev);
    cap.startX = p2.x;
    cap.curX = p2.x;
    cap.curY = p2.y;
    cap.startAt = Date.now();
    cap.lastSampleAt = cap.startAt;
    cap.lastX = p2.x;
    cap.moved = 0;
    cap.samples = [];
    try { stage.setPointerCapture(ev.pointerId); } catch (e) { /* ignore */ }
  });
  stage.addEventListener('pointermove', function (ev) {
    if (!cap.tracking) return;
    ev.preventDefault();
    var p = stagePoint(ev);
    // 拼图块初始在左侧，位移量 = 指针相对按下点的横移，即块的新横坐标
    var offset = Math.max(0, Math.min(310, p.x - cap.startX));
    cap.curX = offset;
    cap.curY = p.y;
    cap.moved = Math.max(cap.moved, offset);
    movePiece(offset);
    var now = Date.now();
    if (now - cap.lastSampleAt >= 60 && cap.samples.length < 50) {
      var dx = p.x - cap.lastX;
      cap.samples.push({
        pointDiff: Math.round(Math.abs(dx) * 100) / 100,
        timeDiff: now - cap.lastSampleAt
      });
      cap.lastSampleAt = now;
      cap.lastX = p.x;
    }
  });
  stage.addEventListener('pointerup', function (ev) {
    if (!cap.tracking) return;
    ev.preventDefault();
    cap.tracking = false;
    finishCaptcha();
  });
  stage.addEventListener('pointercancel', function () { cap.tracking = false; });

  function buildProof() {
    return {
      points: cap.type === 1 ? [{ x: Math.round(cap.curX * 100) / 100, y: Math.round(cap.curY * 100) / 100 }] : cap.taps,
      rates: cap.samples,
      drag_time: Math.max(0, Date.now() - cap.startAt)
    };
  }

  function finishCaptcha() {
    // 未发生真实拖拽时不提交空轨迹：服务端只会回"参数错误"，
    // 刷新拼图并提示用户正确操作
    if (cap.type === 1 && (!cap.moved || cap.moved < 8)) {
      $('#captchaErr').textContent = '请按住下方滑块向右拖动，使拼图块对准缺口';
      loadCaptcha();
      return;
    }
    var proof = buildProof();
    if (!proof.points.length) return;
    $('#captchaState').textContent = '正在验证…';
    post('/_admin/api/login/captcha/check', proof).then(function (d) {
      toast(d.msg || '验证通过');
      var cb = captchaCB;
      closeCaptcha(true);
      if (cb) { var r = cb(); if (r && r.catch) r.catch(function (e) { toast(e.message, true); }); }
    }).catch(function (e) {
      $('#captchaErr').textContent = e.message;
      $('#captchaState').textContent = '';
      loadCaptcha();
    });
  }

  $('#captchaRefresh').addEventListener('click', function () {
    $('#captchaErr').textContent = '';
    loadCaptcha();
  });
  $('#captchaClose').addEventListener('click', function () { closeCaptcha(false); });
  $('#captchaModal').addEventListener('click', function (ev) {
    if (ev.target === $('#captchaModal')) closeCaptcha(false);
  });
  $('#captchaDone').addEventListener('click', finishCaptcha);

  $('#btnRefresh').addEventListener('click', function () {
    post('/_admin/api/refresh').then(function (d) { toast(d.msg || '状态正常'); loadStatus(); })
      .catch(function (e) { toast(e.message, true); });
  });

  $('#setFamilyEnabled').addEventListener('change', function () {
    var box = this;
    var enabled = box.checked;
    box.disabled = true;
    state.pendingSettings = true;
    post('/_admin/api/settings', { scope: 'family', family_enabled: enabled }).then(function () {
      state.familyEnabled = enabled;
      state.quotaAt = 0;
      applyFamilyVisibility();
      if (enabled) loadList();
      toast(enabled ? '家庭云已启用' : '家庭云已关闭');
    }).catch(function (e) {
      box.checked = !enabled;
      toast(e.message, true);
    }).then(function () { box.disabled = false; state.pendingSettings = false; });
  });

  // 上传中转开关：开启时服务端会先在家庭云根目录创建中转文件夹，失败则开关不生效
  $('#setFamilyTransfer').addEventListener('change', function () {
    var box = this;
    var enabled = box.checked;
    box.disabled = true;
    state.pendingSettings = true;
    post('/_admin/api/settings', { scope: 'family', family_transfer: enabled }).then(function () {
      toast(enabled ? '已开启上传中转，家庭云中转文件夹已就绪' : '已关闭上传中转');
    }).catch(function (e) {
      box.checked = !enabled;
      toast(e.message, true);
    }).then(function () { box.disabled = false; state.pendingSettings = false; });
  });

  $('#btnLogout').addEventListener('click', function () {
    if (!confirm('退出后 WebDAV 将无法访问天翼云盘，确定退出？')) return;
    post('/_admin/api/logout').then(function () {
      state.quotaAt = 0;
      state.items = [];
      loadStatus();
      toast('已退出登录');
    }).catch(function (e) { toast(e.message, true); });
  });

  // ---- 文件（个人云 / 家庭云 双栏）----
  function joinPath(dir, name) { return dir ? dir + '/' + name : name; }

  var ICON_DIR = '<span class="ico"><svg viewBox="0 0 24 24" width="18" height="18"><path d="M3 6.5A2.5 2.5 0 0 1 5.5 4h3.2c.7 0 1.3.3 1.8.8l1 1.2h7A2.5 2.5 0 0 1 21 8.5v9A2.5 2.5 0 0 1 18.5 20h-13A2.5 2.5 0 0 1 3 17.5v-11z" fill="#f0b429"/></svg></span>';
  var ICON_FILE = '<span class="ico"><svg viewBox="0 0 24 24" width="18" height="18"><path d="M6 3.5A1.5 1.5 0 0 1 7.5 2h6L19 7.5v13A1.5 1.5 0 0 1 17.5 22h-10A1.5 1.5 0 0 1 6 20.5v-17z" fill="#9fb0c6"/><path d="M13.5 2.2V7a1 1 0 0 0 1 1h4.8" fill="#dbe6f3"/></svg></span>';

  function Panel(space, pid) {
    this.space = space;
    this.el = $('#panel-' + pid);
    this.path = '';
    this.items = [];
    this.selected = {};
    this.queue = [];
    this.uploading = 0;
    this.pending = 0;
    var self = this;
    var E = function (role) { return self.el.querySelector('[data-role="' + role + '"]'); };
    this.E = E;
    this.body = E('body'); this.crumb = E('crumb'); this.search = E('search');
    this.checkAll = E('checkAll'); this.uploads = E('uploads'); this.fileInput = E('fileInput');

    // 工具栏按钮
    $$('[data-act]', this.el).forEach(function (b) {
      b.addEventListener('click', function () {
        var act = b.getAttribute('data-act');
        if (act === 'up') self.up();
        else if (act === 'reload') self.load();
        else if (act === 'mkdir') self.mkdir();
        else if (act === 'upload') { if (!state.loggedIn) { toast('请先登录', true); return; } self.fileInput.click(); }
        else if (act === 'delete') self.deleteSelected();
        else if (act === 'toggleRO') toggleReadOnly();
        else if (act === 'rootinfo') toast('家庭云始终显示整个云盘，不使用个人云的根目录限制');
        else if (act === 'browse') openDirBrowser(self.E('mp').value, self.E('mp'));
        else if (act === 'domount') self.doMount();
        else if (act === 'dounmount') self.doUnmount();
      });
    });
    // 搜索条件变化时清空勾选并重绘（只能有一个 input 监听，否则界面与选中状态不一致）
    this.search.addEventListener('input', function () {
      self.selected = {}; self.checkAll.checked = false; self.render();
    });

    // 挂载弹层打开时刷新该空间的挂载状态
    var mountChip = self.el.querySelector('.qb-chip[data-pop^="mountPop"]');
    if (mountChip) mountChip.addEventListener('click', function () { self.loadFuse(); });

    // 各空间自己的根目录弹层（家庭云固定整个云盘）
    var rootPop = E('rootPop'), rootInput = E('setFileRoot'), useCurrent = E('useCurrent');
    if (useCurrent) useCurrent.addEventListener('click', function () {
      rootInput.value = self.path || '';
      toast(self.path ? ('已填入当前目录 /' + self.path) : '当前是云盘根目录，留空即整个云盘');
    });
    if (rootPop) rootPop.addEventListener('submit', function (ev) {
      ev.preventDefault();
      var btn = this.querySelector('button[type=submit]');
      btn.disabled = true;
      state.pendingSettings = true;
      var val = (rootInput.value || '').trim().replace(/^\/+|\/+$/g, '');
      post('/_admin/api/settings', {
        scope: 'paths',
        file_root: val,
        file_root_read_only: state.fileReadOnly
      }).then(function (d) {
        toast(d.msg || '已保存');
        state.fileRoot = String(d.file_root || '').replace(/^\/+|\/+$/g, '');
        rootInput.value = state.fileRoot;
        updateRootChip();
        rootPop.hidden = true;
        var chip = rootPop.parentNode.querySelector('.qb-chip.active');
        if (chip) chip.classList.remove('active');
        if (state.tab === 'files') { self.path = state.fileRoot; self.load(); }
        loadSettings();
      }).catch(function (e) { toast(e.message, true); })
        .then(function () { btn.disabled = false; state.pendingSettings = false; });
    });

    this.checkAll.addEventListener('change', function () {
      var on = this.checked, q = (self.search.value || '').trim().toLowerCase();
      self.selected = {};
      self.items.forEach(function (it, i) {
        if (!q || it.name.toLowerCase().indexOf(q) >= 0) self.selected[i] = on;
      });
      $$('[data-check]', self.el).forEach(function (cb) { cb.checked = !!self.selected[Number(cb.getAttribute('data-check'))]; });
    });
    this.crumb.addEventListener('click', function (ev) {
      var a = ev.target.closest('[data-crumb]'); if (!a) return;
      ev.preventDefault(); self.openDir(a.getAttribute('data-crumb'));
    });
    this.body.addEventListener('click', function (ev) {
      var t = ev.target.closest('[data-act]'); if (!t) return;
      ev.preventDefault();
      var it = self.items[Number(t.getAttribute('data-i'))]; if (!it) return;
      var full = joinPath(self.path, it.name), act = t.getAttribute('data-act');
      if (state.fileReadOnly && (act === 'rename' || act === 'move' || act === 'delete' || act === 'transfer')) {
        toast('目录为只读，不能修改文件', true); return;
      }
      if (act === 'open') { self.openDir(full); return; }
      if (act === 'download') {
        window.location.href = '/_admin/api/download?space=' + encodeURIComponent(self.space) + '&path=' + encodeURIComponent(full);
        return;
      }
      if (act === 'rename') {
        var nn = prompt('新的名称：', it.name); if (!nn || nn === it.name) return;
        post('/_admin/api/rename?space=' + encodeURIComponent(self.space), { path: full, name: nn }).then(function () { toast('已重命名'); self.load(); }).catch(function (e) { toast(e.message, true); });
        return;
      }
      if (act === 'move') {
        var dst = prompt('移动到目录（留空表示根目录）：', '/'); if (dst === null) return;
        post('/_admin/api/move?space=' + encodeURIComponent(self.space), { path: full, dst: dst }).then(function (d) {
          var r = (d.results || [])[0] || {}; if (r.ok) { toast('已移动'); self.load(); } else toast(r.error || '移动失败', true);
        }).catch(function (e) { toast(e.message, true); });
        return;
      }
      if (act === 'transfer') {
        // 跨云转存：个人云 → 家庭云 / 家庭云 → 个人云（云端直转，不消耗本机流量）。
        // 按钮仅在家庭云启用时渲染（family-only），这里静默兜底，不弹错误提示。
        if (!state.familyEnabled) return;
        var targetName = self.space === 'personal' ? '家庭云' : '个人云';
        var tdst = prompt('转存到' + targetName + '的目录（留空表示' + targetName + '根目录）：', '/');
        if (tdst === null) return;
        post('/_admin/api/transfer?space=' + encodeURIComponent(self.space), { path: full, dst: tdst }).then(function (d) {
          var r = (d.results || [])[0] || {};
          if (r.ok) {
            toast('已转存到' + targetName);
            self.load();
            // 目标空间列表同步刷新（guard 已清全部缓存，重新拉取即为最新）
            var other = panels[self.space === 'personal' ? 'family' : 'personal'];
            if (other && state.familyEnabled) other.load();
          } else toast(r.error || '转存失败', true);
        }).catch(function (e) { toast(e.message, true); });
        return;
      }
      if (act === 'delete') {
        if (!confirm('确定删除「' + it.name + '」？此操作不可恢复。')) return;
        post('/_admin/api/delete?space=' + encodeURIComponent(self.space), { path: full }).then(function (d) {
          var r = (d.results || [])[0] || {}; if (r.ok) { toast('已删除'); self.load(); } else toast(r.error || '删除失败', true);
        }).catch(function (e) { toast(e.message, true); });
      }
    });
    this.body.addEventListener('change', function (ev) {
      var cb = ev.target;
      if (cb && cb.hasAttribute('data-check')) self.selected[Number(cb.getAttribute('data-check'))] = cb.checked;
    });
    this.fileInput.addEventListener('change', function () {
      var files = Array.prototype.slice.call(this.files || []); this.value = '';
      if (!files.length) return;
      files.forEach(function (f) { self.queue.push(f); });
      self.uploads.hidden = false;
      self.pending += files.length;
      self.pump();
    });
  }

  Panel.prototype.load = function (retried) {
    var self = this;
    if (!state.loggedIn) { this.body.innerHTML = '<tr><td colspan="5" class="loading">请先在「概览」登录</td></tr>'; return; }
    this.body.innerHTML = '<tr><td colspan="5" class="loading">加载中…</td></tr>';
    api('/_admin/api/list?space=' + encodeURIComponent(this.space) + '&path=' + encodeURIComponent(this.path)).then(function (d) {
      // 根目录在另一个空间不可用（GET 不写配置），由前端显式回退一次
      if (d.root_invalid && !retried && self.path) {
        self.path = '';
        self.load(true);
        return;
      }
      self.items = d.items || [];
      self.path = d.path || '';
      self.selected = {}; self.checkAll.checked = false;
      self.render();
    }).catch(function (e) {
      self.body.innerHTML = '<tr><td colspan="5" class="err">' + esc(e.message) + '</td></tr>';
    });
  };

  Panel.prototype.render = function () {
    var self = this, q = (this.search.value || '').trim().toLowerCase(), rows = [];
    // 面包屑
    var parts = this.path ? this.path.split('/') : [], acc = '', html = '<a href="#" data-crumb="">根目录</a>';
    parts.forEach(function (seg) {
      acc = acc ? acc + '/' + seg : seg;
      html += '<span class="sep">/</span><a href="#" data-crumb="' + esc(acc) + '">' + esc(seg) + '</a>';
    });
    this.crumb.innerHTML = html;
    this.items.forEach(function (it, i) {
      if (q && it.name.toLowerCase().indexOf(q) < 0) return;
      var checked = self.selected[i] ? ' checked' : '';
      var nameCell = it.dir
        ? ICON_DIR + '<a href="#" data-act="open" data-i="' + i + '">' + esc(it.name) + '</a>'
        : ICON_FILE + '<span>' + esc(it.name) + '</span>';
      var virtualDir = it.dir && (String(it.id) === '0' || String(it.id).charAt(0) === '-');
      var actions = it.dir ? '<button class="mini" data-act="open" data-i="' + i + '">打开</button>'
        : '<button class="mini" data-act="download" data-i="' + i + '">下载</button>';
      if (!virtualDir && !state.fileReadOnly) {
        actions += '<button class="mini" data-act="rename" data-i="' + i + '">重命名</button>';
        actions += '<button class="mini" data-act="move" data-i="' + i + '">移动</button>';
        // 跨云转存按钮：个人云行显示「转家庭云」，家庭云行显示「转个人云」。
        // 带 family-only 类，由 applyFamilyVisibility 按家庭云开关统一显隐。
        actions += '<button class="mini family-only" data-act="transfer" data-i="' + i + '">' + (self.space === 'personal' ? '转家庭云' : '转个人云') + '</button>';
        actions += '<button class="mini danger" data-act="delete" data-i="' + i + '">删除</button>';
      }
      rows.push('<tr><td class="c-check">' + (virtualDir ? '' : '<input type="checkbox" data-check="' + i + '"' + checked + '>') + '</td>'
        + '<td class="c-name">' + nameCell + '</td>'
        + '<td class="c-size">' + (it.dir ? '—' : fmtSize(it.size)) + '</td>'
        + '<td class="c-time">' + esc(fmtTime(it.mtime)) + '</td>'
        + '<td class="c-act">' + actions + '</td></tr>');
    });
    this.body.innerHTML = rows.length ? rows.join('') : '<tr><td colspan="5" class="loading">空目录</td></tr>';
    this.E('empty').hidden = rows.length > 0;
    // 新渲染的行包含 .family-only 转存按钮，需按家庭云开关重新应用显隐
    applyFamilyVisibility();
  };

  Panel.prototype.openDir = function (p) {
    this.path = p.replace(/^\/+|\/+$/g, '');
    this.search.value = '';
    this.load();
  };

  Panel.prototype.up = function () {
    if (!this.path) return;
    var parts = this.path.split('/'); parts.pop();
    this.openDir(parts.join('/'));
  };

  Panel.prototype.mkdir = function () {
    if (state.fileReadOnly) { toast('目录为只读，不能新建文件夹', true); return; }
    if (!state.loggedIn) { toast('请先登录', true); return; }
    var name = prompt('新建文件夹名称：'); if (!name) return;
    var self = this;
    post('/_admin/api/mkdir?space=' + encodeURIComponent(this.space), { path: this.path, name: name }).then(function () {
      toast('文件夹已创建'); self.load();
    }).catch(function (e) { toast(e.message, true); });
  };

  Panel.prototype.deleteSelected = function () {
    if (state.fileReadOnly) { toast('目录为只读，不能删除', true); return; }
    var self = this, paths = [];
    Object.keys(this.selected).forEach(function (i) {
      if (self.selected[i] && self.items[i]) paths.push(joinPath(self.path, self.items[i].name));
    });
    if (!paths.length) { toast('请先勾选文件', true); return; }
    if (!confirm('确定删除选中的 ' + paths.length + ' 项？此操作不可恢复。')) return;
    post('/_admin/api/delete?space=' + encodeURIComponent(this.space), { paths: paths }).then(function (d) {
      var okCount = (d.results || []).filter(function (r) { return r.ok; }).length;
      toast('已删除 ' + okCount + ' 项'); self.load();
    }).catch(function (e) { toast(e.message, true); });
  };

  Panel.prototype.pump = function () {
    var self = this;
    if (this.uploading >= 2) return;
    var file = this.queue.shift();
    if (!file) { if (this.pending === 0) this.load(); return; }
    this.uploading++;
    this.uploadOne(file).then(function () {
      self.uploading--; self.pending--;
      if (self.pending <= 0) { self.pending = 0; self.load(); loadQuota(); }
      self.pump();
    });
  };

  Panel.prototype.uploadOne = function (file) {
    var self = this;
    return new Promise(function (resolve) {
      var row = document.createElement('div');
      row.className = 'up-row';
      row.innerHTML = '<div class="up-name">' + esc(file.name) + '</div><div class="bar"><i></i></div><div class="up-state">上传中</div>';
      self.uploads.appendChild(row);
      var bar = row.querySelector('.bar i'), st = row.querySelector('.up-state');
      var xhr = new XMLHttpRequest();
      xhr.open('POST', '/_admin/api/upload?space=' + encodeURIComponent(self.space) + '&path=' + encodeURIComponent(self.path) + '&overwrite=1');
      xhr.setRequestHeader('X-Requested-With', 'tianyi-admin');
      xhr.upload.onprogress = function (e) {
        if (!e.lengthComputable) return;
        var pc = e.loaded / e.total * 100;
        bar.style.width = pc.toFixed(1) + '%';
        if (pc >= 99) st.textContent = '校验中…';
      };
      xhr.onload = function () {
        var j = null; try { j = JSON.parse(xhr.responseText); } catch (e) { /* ignore */ }
        if (xhr.status >= 200 && xhr.status < 300 && j && j.ok) {
          var r = (j.data.results || [])[0] || {};
          if (r.ok) { bar.style.width = '100%'; bar.className = 'ok'; st.textContent = r.rapid ? '秒传完成' : '上传完成'; }
          else { bar.className = 'bad'; st.textContent = '失败：' + (r.error || '未知错误'); }
        } else { bar.className = 'bad'; st.textContent = '失败：' + ((j && j.error) || ('HTTP ' + xhr.status)); }
        resolve();
      };
      xhr.onerror = function () { bar.className = 'bad'; st.textContent = '网络错误'; resolve(); };
      var fd = new FormData(); fd.append('file', file, file.name); xhr.send(fd);
    });
  };

  // 本空间独立的 FUSE 挂载
  Panel.prototype.loadFuse = function () {
    var self = this;
    api('/_admin/api/fuse?space=' + encodeURIComponent(this.space)).then(function (d) {
      var mounted = !!d.mounted;
      var pill = self.E('fusePill');
      if (pill) {
        pill.textContent = mounted ? '已挂载' : (d.supported === false ? '不支持' : '未挂载');
        pill.className = 'pill' + (mounted ? ' ok' : '');
        var chip = pill.closest('.qb-chip');
        if (chip) chip.classList.toggle('on', mounted);
      }
      var mountBtn = self.el.querySelector('[data-act="domount"]');
      var unmountBtn = self.el.querySelector('[data-act="dounmount"]');
      if (mountBtn) mountBtn.disabled = mounted;
      if (unmountBtn) unmountBtn.disabled = !mounted;
      if (d.mountpoint) self.E('mp').value = d.mountpoint;
      var allowBox = self.E('allowOther');
      if (allowBox) allowBox.checked = !!d.allow_other_cfg;
      self.E('mountHint').textContent = d.error || (d.mounted ? ('挂载于 ' + (d.mountpoint || '—')) : '本空间可单独挂载到一个本地目录');
    }).catch(function (e) { self.E('mountHint').textContent = e.message; });
  };

  Panel.prototype.closeMountPop = function () {
    var pop = this.E('mountPop');
    if (pop) pop.hidden = true;
    var chip = this.el.querySelector('.qb-chip[data-pop^="mountPop"]');
    if (chip) chip.classList.remove('active');
  };

  Panel.prototype.doMount = function () {
    var self = this, mp = (this.E('mp').value || '').trim();
    if (!mp) { toast('请填写挂载位置', true); return; }
    var allowBox = this.E('allowOther');
    var allowOther = allowBox ? !!allowBox.checked : false;
    post('/_admin/api/fuse/mount', { space: this.space, mountpoint: mp, allow_other: allowOther, auto: true }).then(function () {
      toast('已挂载'); self.closeMountPop(); self.loadFuse();
    }).catch(function (e) { toast(e.message, true); });
  };

  Panel.prototype.doUnmount = function () {
    var self = this;
    post('/_admin/api/fuse/unmount', { space: this.space, auto: false }).then(function () {
      toast('已卸载'); self.closeMountPop(); self.loadFuse();
    }).catch(function (e) { toast(e.message, true); });
  };

  var panels = {};
  function loadList() {
    if (!panels.personal) return;
    panels.personal.load();
    if (state.familyEnabled && panels.family) panels.family.load();
  }

  // 初始化双栏面板；state.path 作为个人面板路径的别名，兼容旧代码
  panels.personal = new Panel('personal', 'personal');
  panels.family = new Panel('family', 'family');
  Object.defineProperty(state, 'path', {
    get: function () { return panels.personal ? panels.personal.path : ''; },
    set: function (v) { if (panels.personal) panels.personal.path = v; },
    configurable: true
  });

  // ---- FUSE 挂载（每个空间独立，状态由各面板自行刷新）----
  function loadFuse() {
    if (!panels.personal) return;
    panels.personal.loadFuse();
    if (state.familyEnabled && panels.family) panels.family.loadFuse();
  }

  // ---- 布局固定为上下结构 ----
  $$('.dual-space').forEach(function (d) { d.classList.add('single'); });

  // ---- 工具栏快捷设置（个人云 / 家庭云各一组）----
  function updateRootChip() {
    $$('[data-role="rootVal"]').forEach(function (e) {
      var inFamily = !!e.closest('#panel-family');
      e.textContent = inFamily ? '整个云盘' : (state.fileRoot || '整个云盘');
    });
    var input = $('#panel-personal [data-role="setFileRoot"]');
    if (input) input.value = state.fileRoot;
  }
  $$('.qb-chip[data-pop]').forEach(function (b) {
    b.addEventListener('click', function (ev) {
      ev.stopPropagation();
      var p = $('#' + b.dataset.pop);
      if (!p) return;
      var show = p.hidden;
      $$('.qb-pop').forEach(function (x) { x.hidden = true; });
      $$('.qb-chip').forEach(function (x) { x.classList.remove('active'); });
      if (show) {
        var input = p.querySelector('[data-role="setFileRoot"]');
        if (input) input.value = state.fileRoot;
        p.hidden = false;
        b.classList.add('active');
      }
    });
  });
  document.addEventListener('click', function (ev) {
    if (ev.target.closest('.qb') || ev.target.closest('.modal')) return;
    $$('.qb-pop').forEach(function (x) { x.hidden = true; });
    $$('.qb-chip').forEach(function (x) { x.classList.remove('active'); });
  });

  // ---- 只读保护 ----
  function updateROButton() {
    $$('[data-role="roState"]').forEach(function (s) { s.textContent = state.fileReadOnly ? '开' : '关'; });
    $$('[data-act="toggleRO"]').forEach(function (b) { b.classList.toggle('on', state.fileReadOnly); });
  }

  function applyReadOnlyState() {
    updateROButton();
    var ro = state.fileReadOnly;
    $$('.space-panel').forEach(function (p) {
      ['.toolbar [data-act="mkdir"]', '.toolbar [data-act="upload"]', '.toolbar [data-act="delete"]'].forEach(function (sel) {
        p.querySelectorAll(sel).forEach(function (el) { el.disabled = ro; });
      });
    });
  }

  function toggleReadOnly() {
    var want = !state.fileReadOnly;
    $$('[data-act="toggleRO"]').forEach(function (b) { b.disabled = true; });
    state.pendingSettings = true;
    post('/_admin/api/settings', {
      scope: 'paths',
      file_root: state.fileRoot,
      file_root_read_only: want
    }).then(function (d) {
      state.fileReadOnly = !!d.file_root_read_only;
      applyReadOnlyState();
      toast(state.fileReadOnly ? '已开启只读保护' : '已关闭只读保护');
      if (state.tab === 'files') loadList();
    }).catch(function (e) { toast(e.message, true); })
      .then(function () {
        $$('[data-act="toggleRO"]').forEach(function (b) { b.disabled = false; });
        state.pendingSettings = false;
      });
  }

  // ---- 目录选择 ----
  var dirState = { path: '', target: 'fusePath' };

  function openDirBrowser(start, target) {
    dirState.targetEl = (target && target.tagName) ? target : null;
    dirState.target = dirState.targetEl ? '' : (target || 'fusePath');
    $('#dirModal').hidden = false;
    browseDir(start || (dirState.targetEl ? dirState.targetEl.value : ($('#' + dirState.target) ? $('#' + dirState.target).value : '')) || '');
  }

  function browseDir(p) {
    api('/_admin/api/browse' + (p ? '?path=' + encodeURIComponent(p) : '')).then(function (d) {
      dirState.path = d.path;
      $('#dirInfo').textContent = d.path;
      var parts = d.path.split('/').filter(Boolean);
      var crumb = '<a href="#" data-dir="/">根目录</a>';
      var acc = '';
      parts.forEach(function (seg) {
        acc += '/' + seg;
        crumb += '<span class="sep">/</span><a href="#" data-dir="' + esc(acc) + '">' + esc(seg) + '</a>';
      });
      $('#dirCrumb').innerHTML = crumb;
      var html = '';
      if (d.parent) html += '<div class="dir-item" data-dir="' + esc(d.parent) + '">↑ 上级目录</div>';
      (d.dirs || []).forEach(function (it) {
        html += '<div class="dir-item" data-dir="' + esc(it.path) + '">' + ICON_DIR + '<span>' + esc(it.name) + '</span></div>';
      });
      $('#dirList').innerHTML = html || '<div class="hint" style="margin:12px 0">没有更深的目录了</div>';
    }).catch(function (e) { toast(e.message, true); });
  }

  $('#dirClose').addEventListener('click', function () { $('#dirModal').hidden = true; });
  $('#dirCancel').addEventListener('click', function () { $('#dirModal').hidden = true; });
  $('#dirPick').addEventListener('click', function () {
    if (dirState.path) { if (dirState.targetEl) dirState.targetEl.value = dirState.path; else { var t = $('#' + dirState.target); if (t) t.value = dirState.path; } }
    $('#dirModal').hidden = true;
  });
  $('#dirList').addEventListener('click', function (ev) {
    var it = ev.target.closest('[data-dir]');
    if (it) browseDir(it.getAttribute('data-dir'));
  });
  $('#dirCrumb').addEventListener('click', function (ev) {
    var a = ev.target.closest('[data-dir]');
    if (a) { ev.preventDefault(); browseDir(a.getAttribute('data-dir')); }
  });
  $('#dirModal').addEventListener('click', function (ev) {
    if (ev.target === this) this.hidden = true;
  });

  // ---- 设置 ----
  function loadSettings() {
    api('/_admin/api/settings').then(function (d) {
      $('#setDavEnabled').checked = d.webdav_enabled !== false;
      state.fileRoot = String(d.file_root || '').replace(/^\/+|\/+$/g, '');
      state.fileReadOnly = !!d.file_root_read_only;
      updateRootChip();
      updateROButton();
      $('#setDavUser').value = d.webdav_user || '';
      $('#setDavPass').value = '';
      $('#setDavPass').placeholder = d.webdav_pass_set ? '已设置，留空不修改' : '未设置';
      $('#setAdminPass').value = '';
      $('#setAdminPass').placeholder = d.admin_locked ? '已启用，留空不修改' : '未启用';
      $('#btnAdminLogout').hidden = !d.admin_locked;
      $('#setRateDown').value = d.rate_limit_download || '';
      $('#setRateUp').value = d.rate_limit_upload || '';
      $('#settingsInfo').innerHTML =
        '<div><span>配置文件</span><code>' + esc(d.config_path || '—') + '</code></div>'
        + '<div><span>日志文件</span><code>' + esc(d.log_file || '未配置') + '</code></div>'
        + '<div><span>管理密码</span><code>' + (d.admin_locked ? '已启用' : '未启用') + '</code></div>'
        + '<div><span>WebDAV 认证</span><code>' + (d.webdav_user ? '已启用（' + esc(d.webdav_user) + '）' : '未启用') + '</code></div>'
        + '<div><span>WebDAV 端口</span><code>' + esc(d.dav_port || '5255') + '</code></div>';
    }).catch(function (e) {
      $('#settingsInfo').innerHTML = '<div class="err">' + esc(e.message) + '</div>';
    });
  }

  var currentUpdate = null;
  function renderUpdate(d) {
    currentUpdate = d;
    $('#updateInfo').innerHTML =
      '<div><span>当前版本</span><code>' + esc(d.current_version || '—') + '</code></div>'
      + '<div><span>最新版本</span><code>' + esc(d.latest_version || '—') + '</code></div>'
      + '<div><span>发布时间</span><code>' + esc(d.published_at || '—') + '</code></div>'
      + '<div><span>更新资产</span><code>' + esc(d.asset || '—') + '</code></div>';
    $('#updateState').textContent = d.update_available ? ('可更新到 ' + d.latest_version) : '已是最新版本';
    $('#btnDoUpdate').hidden = !d.update_available;
    $('#btnDoUpdate').textContent = '更新到 ' + (d.latest_version || '最新版本');
  }

  function checkUpdate(force) {
    var btn = $('#btnCheckUpdate');
    if (!state.loggedIn || !btn) return;
    btn.disabled = true;
    $('#updateState').textContent = '检查中…';
    api('/_admin/api/update/check' + (force ? '?force=1' : '')).then(function (d) {
      renderUpdate(d);
      if (force) toast(d.update_available ? ('发现新版本 ' + d.latest_version) : '已是最新版本');
    }).catch(function (e) {
      $('#updateState').textContent = '检查失败';
      $('#updateInfo').innerHTML = '<div class="err">' + esc(e.message) + '</div>';
    }).then(function () { btn.disabled = false; });
  }

  $('#btnCheckUpdate').addEventListener('click', function () { checkUpdate(true); });
  $('#btnDoUpdate').addEventListener('click', function () {
    if (!currentUpdate || !currentUpdate.update_available) return;
    if (!confirm('确定更新到 ' + currentUpdate.latest_version + '？更新期间服务会短暂中断。')) return;
    var btn = this;
    btn.disabled = true;
    $('#updateState').textContent = '更新中…';
    post('/_admin/api/update', { version: currentUpdate.latest_version }).then(function (d) {
      toast(d.message || '更新完成');
      $('#updateState').textContent = d.restart_scheduled ? '正在重启' : '更新完成';
      if (d.restart_scheduled) setTimeout(function () { location.reload(); }, 6000);
      else checkUpdate(true);
    }).catch(function (e) {
      toast(e.message, true);
      $('#updateState').textContent = '更新失败';
    }).then(function () { btn.disabled = false; });
  });

  $('#formDav').addEventListener('submit', function (ev) {
    ev.preventDefault();
    var btn = $('#btnSaveDav');
    btn.disabled = true;
    post('/_admin/api/settings', {
      scope: 'webdav',
      webdav_user: $('#setDavUser').value,
      webdav_pass: $('#setDavPass').value,
      clear_webdav_pass: $('#setDavClear').checked,
      webdav_enabled: $('#setDavEnabled').checked
    }).then(function (d) {
      toast(d.msg || '已保存');
      $('#setDavPass').value = '';
      $('#setDavClear').checked = false;
      loadSettings();
      loadStatus();
    }).catch(function (e) { toast(e.message, true); })
      .then(function () { btn.disabled = false; });
  });

  $('#formAdmin').addEventListener('submit', function (ev) {
    ev.preventDefault();
    if (!$('#setAdminPass').value) {
      toast('请输入新密码', true);
      return;
    }
    var btn = $('#btnSaveAdmin');
    btn.disabled = true;
    post('/_admin/api/settings', {
      scope: 'admin',
      admin_pass: $('#setAdminPass').value
    }).then(function (d) {
      toast(d.msg || '已保存');
      $('#setAdminPass').value = '';
      if (d.admin_changed) {
        setTimeout(function () { location.reload(); }, 800);
      } else {
        loadSettings();
      }
    }).catch(function (e) { toast(e.message, true); })
      .then(function () { btn.disabled = false; });
  });

  $('#formRate').addEventListener('submit', function (ev) {
    ev.preventDefault();
    var btn = $('#btnSaveRate');
    btn.disabled = true;
    post('/_admin/api/settings', {
      scope: 'limits',
      rate_limit_download: $('#setRateDown').value,
      rate_limit_upload: $('#setRateUp').value
    }).then(function (d) {
      toast(d.msg || '已保存');
      loadSettings();
    }).catch(function (e) { toast(e.message, true); })
      .then(function () { btn.disabled = false; });
  });

  $('#btnAdminLogout').addEventListener('click', function () {
    post('/_admin/api/admin-logout').then(function () {
      location.reload();
    }).catch(function (e) { toast(e.message, true); });
  });

  // ---- 日志 ----
  function loadLogs() {
    api('/_admin/api/logs?lines=300').then(function (d) {
      $('#logPath').textContent = d.file ? d.file : '未配置日志文件';
      var box = $('#logBox');
      var lines = (d.lines && d.lines.length) ? d.lines : ['暂无日志'];
      box.innerHTML = lines.map(colorLogText).join('\n');
      box.scrollTop = box.scrollHeight;
    }).catch(function (e) {
      $('#logBox').innerHTML = colorLogText(e.message);
    });
  }
  $('#btnLogReload').addEventListener('click', loadLogs);
  $('#btnLogClear').addEventListener('click', function () {
    if (!confirm('确定清空当前日志？此操作不可恢复。')) return;
    post('/_admin/api/logs/clear').then(function (d) {
      toast(d.msg || '日志已清空');
      loadLogs();
    }).catch(function (e) { toast(e.message, true); });
  });

  // ---- 初始化 ----
  var origin = location.origin;
  var davPort = '5255';
  function updateDavPort(port) {
    var next = String(port || '5255');
    // WebDAV 服务仅提供明文 HTTP（见 main.go），网关管理页可能是 HTTPS，需固定 http://
    var davUrl = 'http://' + location.hostname + ':' + next + '/';
    if (next !== davPort || $('#davUrl').textContent !== davUrl) {
      davPort = next;
      $('#davUrl').textContent = davUrl;
    }
    var label = $('#davPortLabel');
    if (label) label.textContent = davPort;
  }
  updateDavPort(davPort);
  $('#adminUrl').textContent = origin + '/_admin';

  document.addEventListener('click', function (ev) {
    var b = ev.target.closest('[data-copy]');
    if (!b) return;
    var el = document.getElementById(b.getAttribute('data-copy'));
    if (!el) return;
    var text = el.textContent || '';
    if (navigator.clipboard && navigator.clipboard.writeText) {
      navigator.clipboard.writeText(text).then(function () { toast('已复制'); });
    } else {
      var ta = document.createElement('textarea');
      ta.value = text;
      document.body.appendChild(ta);
      ta.select();
      try { document.execCommand('copy'); toast('已复制'); } catch (e) { toast('复制失败', true); }
      document.body.removeChild(ta);
    }
  });

  loadStatus();
  loadFuse();
  setInterval(loadStatus, STATUS_POLL_MS);
  setInterval(function () {
    if (state.tab === 'logs' && $('#logAuto').checked) loadLogs();
  }, 3000);
  setInterval(function () {
    if (state.tab === 'files') loadFuse();
  }, FUSE_POLL_MS);
})();
