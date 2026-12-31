// Faint dither backdrop for empty Chat and New Task threads. Dots drift out from
// a cluster above the composer once per page render, then stay static.
(function() {
  if (window._ovThreadEmptyStage) return;
  window._ovThreadEmptyStage = true;

  var bayer = [[0, 8, 2, 10], [12, 4, 14, 6], [3, 11, 1, 9], [15, 7, 13, 5]].map(function(r) { return r.map(function(v) { return (v + .5) / 16; }); });
  var images = {};
  var reduced = window.matchMedia ? window.matchMedia('(prefers-reduced-motion: reduce)') : null;

  function noise(x, y) {
    return (Math.sin(x * .011 + Math.sin(y * .007) * 2.1) + Math.sin(y * .013 - x * .004) + Math.sin((x + y) * .006)) / 6 + .5;
  }

  function host(stage) { return stage.closest(':is(#tab-chat,[id^=tab-chat--]), #chat-page-root, #shared-chat-root'); }
  function composer(stage) { var h = host(stage); return h && h.querySelector('.chat-input-shadow-gutter'); }

  // Cover the host from the transcript top down, bleeding into main's padding.
  function position(stage) {
    var h = host(stage), cb = stage.offsetParent;
    if (!h || !cb) return null;
    var hr = h.getBoundingClientRect(), cr = cb.getBoundingClientRect();
    var tr = stage.parentElement.parentElement.getBoundingClientRect();
    var main = stage.closest('#main-content');
    var mr = main ? main.getBoundingClientRect() : hr;
    stage.style.top = Math.round(tr.top - cr.top) + 'px';
    stage.style.left = Math.round(Math.max(mr.left, hr.left - 24) - cr.left) + 'px';
    stage.style.right = Math.round(cr.right - Math.min(mr.right, hr.right + 24)) + 'px';
    stage.style.bottom = Math.round(cr.bottom - Math.min(mr.bottom, hr.bottom + 24)) + 'px';
    var r = stage.getBoundingClientRect();
    return r.width && r.height ? r : null;
  }

  // The canvas is window-wide and centered so panel resizes only clip it, never stretch it.
  function place(stage) {
    var r = position(stage);
    if (!r) return null;
    var canvas = stage.querySelector('canvas');
    var dpr = window.devicePixelRatio || 1;
    var W = Math.ceil(Math.max(r.width, window.innerWidth)), H = Math.ceil(r.height);
    canvas.width = Math.round(W * dpr);
    canvas.height = Math.round(H * dpr);
    canvas.style.width = W + 'px';
    canvas.style.height = H + 'px';
    var ctx = canvas.getContext('2d');
    ctx.setTransform(dpr, 0, 0, dpr, 0, 0);
    return {ctx: ctx, r: r, W: W, H: H, spread: r.width};
  }

  function isLight() {
    return document.documentElement.getAttribute('data-theme') === 'light';
  }

  function stageSrc(stage) {
    return (isLight() && stage.dataset.srcLight) || stage.dataset.src;
  }

  function loadImage(src) {
    var img = images[src];
    if (!img) { img = images[src] = new Image(); img.src = src; }
    return img;
  }

  function dotColor(stage) {
    var probe = document.createElement('i');
    // Use the same compatible theme paint as primary actions, including imported themes.
    probe.style.color = 'var(--ov-primary, var(--ov-primary-action-color))';
    stage.appendChild(probe);
    var color = getComputedStyle(probe).color;
    probe.remove();
    return color;
  }

  function dots(img, W, H, spread, light, plot) {
    var size = H * (light ? 1.04 : 1.08), cx = W / 2, cy = H * (light ? .46 : .44), step = light ? 4 : 5;
    var off = document.createElement('canvas');
    off.width = W; off.height = H;
    var o = off.getContext('2d');
    o.drawImage(img, cx - size / 2, cy - size / 2, size, size);
    var px = o.getImageData(0, 0, W, H).data;
    function lumAt(x, y) {
      if (x < 0 || y < 0 || x >= W || y >= H) return 1;
      var k = (y * W + x) * 4;
      var al = px[k + 3] / 255;
      var l = (px[k] * .3 + px[k + 1] * .59 + px[k + 2] * .11) / 255;
      return l * al + (1 - al);
    }
    var seed = 7;
    function rnd() { return (seed = (seed * 16807) % 2147483647) / 2147483647; }
    for (var y = 0; y < H; y += step) {
      for (var x = 0; x < W; x += step) {
        var i = (y * W + x) * 4;
        var a = px[i + 3] / 255;
        var lum = (px[i] * .3 + px[i + 1] * .59 + px[i + 2] * .11) / 255;
        var d = Math.hypot((x - cx) / (spread * .62), (y - cy) / (H * .72));
        var amb = Math.max(0, noise(x, y) - .6) * Math.max(0, 1 - d);
        var v;
        if (light) {
          var gx = lumAt(x + step, y) - lumAt(x - step, y);
          var gy = lumAt(x, y + step) - lumAt(x, y - step);
          var edge = Math.min(1, Math.hypot(gx, gy) * 1.6);
          v = Math.max(a * (.12 + Math.pow(1 - lum, 1.1) * .95) + edge * .38, amb * .55);
        } else {
          v = Math.max(a * (.25 + lum * .95), amb);
        }
        var jitter = (rnd() - .5) * (light ? .10 : .12);
        if (v > bayer[(y / step) & 3][(x / step) & 3] + jitter) plot(x, y);
      }
    }
    return {cx: cx, cy: cy, size: size};
  }

  function drawStatic(stage) {
    if (stage._ovAwaitingStart) return;
    var img = loadImage(stageSrc(stage));
    if (!img.complete) {
      img.addEventListener('load', function() {
        if (stage.isConnected && !stage.hidden && !stage._ovPlaying) drawStatic(stage);
      }, {once: true});
      return;
    }
    var g = place(stage);
    if (!g) return;
    var light = isLight(), dotSize = light ? 1.5 : 1.6;
    g.ctx.fillStyle = dotColor(stage);
    g.ctx.globalAlpha = light ? .72 : .36;
    dots(img, g.W, g.H, g.spread, light, function(x, y) { g.ctx.fillRect(x, y, dotSize, dotSize); });
    stage.querySelector('canvas').style.opacity = '';
  }

  function play(stage) {
    var img = loadImage(stageSrc(stage));
    if (!img.complete) {
      img.addEventListener('load', function() {
        if (stage.isConnected && !stage.hidden) play(stage);
      }, {once: true});
      return;
    }
    var g = place(stage);
    if (!g) return;
    var light = isLight(), dotSize = light ? 1.5 : 1.6;
    var form = composer(stage);
    var fr = form ? form.getBoundingClientRect() : null;
    var asize = 192;
    var ax = g.W / 2;
    var ay = fr ? fr.top - g.r.top - 40 - asize / 2 : g.H * .3;
    var list = [];
    var geo = dots(img, g.W, g.H, g.spread, light, function(x, y) { list.push(x, y); });
    var k = asize / geo.size, maxR = asize * .42, diag = Math.hypot(g.W, g.H);
    var parts = [];
    for (var i = 0; i < list.length; i += 2) {
      var x = list[i], y = list[i + 1];
      var ox = (x - geo.cx) * k, oy = (y - geo.cy) * k, len = Math.hypot(ox, oy);
      if (len > maxR) { var s = maxR * Math.random() / len; ox *= s; oy *= s; }
      parts.push(x, y, ax + ox, ay + oy, Math.hypot(x - geo.cx, y - geo.cy) / diag * .45 + Math.random() * .25);
    }
    var canvas = stage.querySelector('canvas');
    var color = dotColor(stage);
    var t0 = performance.now(), dur = 1500;
    function frame(now) {
      if (!stage.isConnected || stage.hidden) { stage._ovPlaying = false; return; }
      var T = (now - t0) / dur;
      g.ctx.clearRect(0, 0, g.W, g.H);
      g.ctx.fillStyle = color;
      g.ctx.globalAlpha = light ? .72 : .36;
      for (var j = 0; j < parts.length; j += 5) {
        var t = Math.max(0, Math.min(1, (T - parts[j + 4]) / .6));
        if (t <= 0) continue;
        var e = 1 - Math.pow(1 - t, 3);
        g.ctx.fillRect(parts[j + 2] + (parts[j] - parts[j + 2]) * e, parts[j + 3] + (parts[j + 1] - parts[j + 3]) * e, dotSize, dotSize);
      }
      canvas.style.opacity = String(1 - .45 * (1 - Math.pow(1 - Math.min(1, T), 3)));
      if (T < 1.35) requestAnimationFrame(frame);
      else { stage._ovPlaying = false; drawStatic(stage); }
    }
    stage._ovPlaying = true;
    requestAnimationFrame(frame);
  }

  function init(stage) {
    if (stage._ovInit) return;
    stage._ovInit = true;
    stage._ovAwaitingStart = true;
    loadImage(stageSrc(stage));
    function start() {
      if (!stage._ovAwaitingStart || !stage.isConnected || stage.hidden) return;
      // New Chat hides its composer while resolving the destination. Measuring
      // it then gives a zero rect and sends particles down from above the page.
      var form = composer(stage), r = form && form.getBoundingClientRect();
      if (!r || !r.width || !r.height) return;
      stage._ovAwaitingStart = false;
      stage._ovStart = null;
      if (reduced && reduced.matches) drawStatic(stage);
      else play(stage);
    }
    if (host(stage)) watch(stage);
    function ready() {
      var cur = loadImage(stageSrc(stage));
      function loaded() {
        stage._ovStart = start;
        requestAnimationFrame(start);
      }
      if (cur.complete) loaded();
      else cur.addEventListener('load', loaded, {once: true});
    }
    var splash = document.getElementById('ov-splash');
    if (splash && !splash.classList.contains('ov-splash-out')) document.addEventListener('ov-splash-fading', ready, {once: true});
    else ready();
  }

  function scan() {
    document.querySelectorAll('[data-thread-empty-stage]').forEach(function(stage) {
      // Settings retains the workspace under a hidden wrapper. Its canvas cannot
      // repaint there, so refresh initialized backdrops when the workspace returns.
      if (!stage._ovInit) init(stage);
      else if (stage._ovAwaitingStart) { if (stage._ovStart) stage._ovStart(); }
      else if (!stage._ovPlaying && !stage.hidden) drawStatic(stage);
    });
  }

  function watch(stage) {
    var timer = 0;
    var observer = new ResizeObserver(function() {
      if (!stage.isConnected) { observer.disconnect(); return; }
      if (stage._ovAwaitingStart) { if (stage._ovStart) stage._ovStart(); return; }
      if (stage._ovPlaying || stage.hidden) return;
      var r = position(stage), canvas = stage.querySelector('canvas');
      clearTimeout(timer);
      if (r && (Math.ceil(r.height) !== canvas.offsetHeight || r.width > canvas.offsetWidth)) timer = setTimeout(function() { drawStatic(stage); }, 120);
    });
    observer.observe(host(stage));
    // The host may keep the same size when the resolving composer is revealed.
    var form = composer(stage);
    if (form) observer.observe(form);
  }

  function stageFor(form) {
    var h = form && form.closest && form.closest(':is(#tab-chat,[id^=tab-chat--]), #chat-page-root, #shared-chat-root');
    return h && h.querySelector('[data-thread-empty-stage]');
  }
  document.addEventListener('htmx:beforeRequest', function(event) {
    var elt = event.detail && event.detail.elt;
    if (!elt || (elt.id !== 'task-thread-form' && elt.id !== 'chat-form' && elt.id !== 'shared-chat-form')) return;
    var stage = stageFor(elt);
    if (!stage || stage.hidden) return;
    event.detail.xhr._ovEmptyStage = stage;
    stage.hidden = true;
  });
  document.addEventListener('htmx:afterRequest', function(event) {
    var detail = event.detail || {};
    var xhr = detail.xhr;
    // Live steering also returns 204. Only undo a hide made by this request.
    var stage = xhr && xhr._ovEmptyStage;
    if (!stage || !stage.isConnected || (detail.successful && xhr.status !== 204)) return;
    if (host(stage).querySelector('[data-execution-pair], [data-thread-input-id], [data-chat-input-request-id]')) return;
    stage.hidden = false;
    if (stage._ovStart) stage._ovStart();
    else drawStatic(stage);
  });

  var recolor = 0;
  new MutationObserver(function() {
    cancelAnimationFrame(recolor);
    recolor = requestAnimationFrame(function() {
      document.querySelectorAll('[data-thread-empty-stage]').forEach(function(stage) {
        if (stage._ovInit && !stage._ovPlaying && !stage.hidden) drawStatic(stage);
      });
    });
  }).observe(document.documentElement, {attributes: true, attributeFilter: ['data-theme', 'data-color-theme', 'style']});

  document.addEventListener('htmx:afterSettle', scan);
  document.addEventListener('htmx:historyRestore', scan);
  if (document.readyState === 'loading') document.addEventListener('DOMContentLoaded', scan, {once: true});
  else scan();
})();
