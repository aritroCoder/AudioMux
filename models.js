// Small offline turntable for the dashboard. Generate the mesh once per
// selection. A depth buffer lets WebViews without WebGL draw the same model.
window.modelViewer = (canvas, spin) => {
  const context = canvas.getContext("2d");
  if (!context) return null;
  const {width, height} = canvas;
  const frame = context.createImageData(width, height), depth = new Float32Array(width * height);
  const {sin, cos, PI} = Math;
  const vertices = [], faces = [];
  const signedPow = (x, p) => Math.sign(x) * Math.abs(x) ** p;
  const shell = [64, 77, 100, 45], edge = [115, 130, 150, 85], pad = [43, 48, 59, 22];
  const black = [17, 19, 26, 8], pearl = [209, 214, 221, 80], chrome = [143, 155, 172, 150];

  // Join successive elliptical cross-sections. Average adjacent tangents for
  // smooth normals, keeping separate surfaces at seams and sharp edges.
  function sweep(rows, point, material, sides = 32) {
    const base = vertices.length;
    const at = (i, j) => base + i * sides + (j + sides) % sides;
    for (let i = 0; i <= rows; i++) {
      for (let j = 0; j < sides; j++) {
        vertices.push({p: point(i, j * 2 * PI / sides), material});
        if (i) {
          const a = at(i-1,j), b = at(i-1,j+1), c = at(i,j), d = at(i,j+1);
          faces.push([a,b,c], [c,b,d]);
        }
      }
    }
    const diff = (a, b) => vertices[a].p.map((v, k) => v - vertices[b].p[k]);
    for (let i = 0; i <= rows; i++) {
      for (let j = 0; j < sides; j++) {
        const [a,b,c] = diff(at(i,j+1), at(i,j-1));
        const [x,y,z] = diff(at(Math.min(i+1, rows),j), at(Math.max(i-1,0),j));
        const n = [b*z-c*y, c*x-a*z, a*y-b*x], len = Math.hypot(...n) || 1;
        vertices[at(i,j)].n = n.map(v => v / len);
      }
    }
  }

  function oval(transform, material, x, y, z, rx, ry, rz, power = 1, sides = 24) {
    sweep(14, (i, u) => {
      const v = (i/14 - .5) * 3.14, r = signedPow(cos(v), power);
      return transform(x + rx*signedPow(sin(v), power), y + ry*r*signedPow(cos(u), power), z + rz*r*signedPow(sin(u), power));
    }, material, sides);
  }

  function headphones() {
    // Arched band, underside padding, telescoping rails and swivel joints.
    function band(start, end, radius, thickness, halfWidth, material) {
      sweep(48, (i, u) => {
        const t = start + (end-start)*i/48;
        const r = radius + thickness*signedPow(cos(u), .58);
        return [r*sin(t), .104 + r*cos(t), halfWidth*signedPow(sin(u), .58)];
      }, material, 16);
    }
    band(-1.6, 1.6, .735, .033, .092, shell);
    band(-.91, .91, .69, .049, .093, pad);
    for (const side of [-1, 1]) {
      band(side*1.24, side*1.46, .736, .036, .095, edge);
      band(side*1.465, side*1.718, .736, .043, .105, shell);
      const hinge = (x,y,z) => [side*x,y,z];
      oval(hinge, black, .735,-.022,0, .037,.068,.081,.55);
      oval(hinge, shell, .727,-.113,0, .065,.069,.112,.52);
      // Tip the cups inwards at the bottom.
      const cup = (x,y,z) => [side*(.64 + .98*x + .192*y), -.405 + .98*y - .192*x, z];
      function profile(material, rings) {
        sweep(rings.length-1, (i, u) => {
          const [x,r] = rings[i];
          return cup(x, .465*r*signedPow(cos(u), .91), .363*r*signedPow(sin(u), .91));
        }, material, 48);
      }
      profile(black, [[-.136,.001],[-.13,.61],[-.1,.95],[-.035,.969],[0,.95]]);
      profile(pad, [[-.11,.53],[-.19,.5],[-.252,.54],[-.276,.61],[-.284,.73],[-.272,.88],
        [-.235,.969],[-.18,1],[-.101,.99],[-.071,.95],[-.063,.84]]);
      profile(shell, [[-.072,.88],[-.067,.963],[-.05,.985],[-.028,.977],[-.022,.945]]);
      profile(shell, [[-.018,.944],[.004,.973],[.06,.938],[.111,.854],[.141,.74],[.15,.627]]);
      profile(black, [[.136,.72],[.151,.7],[.159,.67]]);
      profile(shell, [[.151,.69],[.168,.68],[.188,.623],[.212,.48],[.228,.26],[.232,.001]]);
      oval(cup, black, .197,.204,0, .013,.013,.06,.65,16);
      oval(cup, edge, .095,.335,0, .03,.04,.103,.5,16);
      for (const z of [-.105,0,.105]) {
        oval(cup, black, .043,-.416 + Math.abs(z)*.24,z, .027,.022,.04,.52,12);
      }
      if (side === 1) oval(cup, [83,195,249,55], .142,-.315,0, .014,.014,.015);
    }
  }

  function earbuds(model) {
    const stem = /Buds\s*[34]/i.test(model), blade = /Buds\s*4/i.test(model);
    const wing = !stem && /Core|FE/i.test(model), pro = /Pro/i.test(model);
    const body = stem ? pearl : wing ? shell : [117, 115, 155, pro ? 48 : 115];
    for (const side of [-1,1]) {
      const turn = side === 1 ? 1.06 : -.52, tilt = side === 1 ? -.22 : -.34;
      const bud = (x,y,z) => {
        const radial = x*cos(turn) - z*sin(turn);
        return [side*(.60 + radial*cos(tilt) - y*sin(tilt)), y*cos(tilt) + radial*sin(tilt) + (stem ? .31 : -.06) - side*.105,
          z*cos(turn) + x*sin(turn) + side*.09];
      };
      // Housing, faceplate, microphone and charging contacts.
      oval(bud, body, 0,0,0, .322,.37,.353,.88);
      oval(bud, stem ? chrome : black, .151,.025,0, .153,.31,.316,.86);
      oval(bud, body, .198,.026,0, wing ? .119 : .155,.308,.316,wing ? .6 : .86);
      oval(bud, black, wing ? .305 : .33,.148,.077, .021,.023,.058,.62,16);
      oval(bud, black, -.218,-.132,.218, .045,.059,.036);
      for (const z of [-.058,.058]) oval(bud, [200,160,88,95], -.23,-.252,z, .025,.02,.024);
      if (wing) oval(bud, pad, .09,.305,-.118, .089,.18,.217,.76);
      if (!stem || pro || /FE/i.test(model)) {
        // Angled silicone tip with recessed acoustic opening.
        const tip = (x,y,z) => bud(-.25 + x*.91 - y*.4, -.10 + .4*x + y*.91, z);
        oval(tip, black, -.067,0,0, .162,.147,.151);
        oval(tip, stem ? pearl : pad, -.135,0,0, .146,.202,.206,.86);
        oval(tip, black, -.276,0,0, .018,.098,.098);
      }
      if (stem) {
        const stick = (x,y,z) => bud(.241+x, -.444+y, -.093+z+.24*y);
        oval(stick, body, 0,0,0, .11,.56,.119,.35);
        oval(stick, blade ? chrome : body, .087,0,0, .046,.552,.107,.32);
        if (pro) oval(stick, [236,248,255,75], .134,-.183,0, .007,.29,.012,.4,12);
        oval(stick, black, .055,-.55,0, .05,.012,.046);
      }
    }
  }

  // Rasterize shaded triangles at twice the display resolution.
  function triangle(a,b,c) {
    const x0 = Math.max(0, Math.ceil(Math.min(a.x,b.x,c.x))), x1 = Math.min(width-1, Math.max(a.x,b.x,c.x));
    const y0 = Math.max(0, Math.ceil(Math.min(a.y,b.y,c.y))), y1 = Math.min(height-1, Math.max(a.y,b.y,c.y));
    const bx = b.x-a.x, by = b.y-a.y, cx = c.x-a.x, cy = c.y-a.y;
    const det = bx*cy - cx*by;
    if (Math.abs(det) < .001) return;
    const pixels = frame.data, m = a.material;
    for (let y=y0; y<=y1; y++) {
      for (let x=x0; x<=x1; x++) {
        const v = ((x-a.x)*cy - (y-a.y)*cx)/det, w = ((y-a.y)*bx - (x-a.x)*by)/det, u = 1-v-w;
        if (u<0 || v<0 || w<0) continue;
        const z = u*a.z + v*b.z + w*c.z, index = y*width+x;
        if (z < depth[index]) continue;
        depth[index] = z;
        const light = u*a.light + v*b.light + w*c.light, gloss = u*a.gloss + v*b.gloss + w*c.gloss;
        for (let i=0; i<3; i++) pixels[index*4+i] = m[i]*light + gloss;
        pixels[index*4+3] = 255;
      }
    }
  }

  let angle = -.65, key = "", visible = true, paused = false, drag, timer, last;
  function draw() {
    const s = sin(angle), c = cos(angle);
    depth.fill(-Infinity);
    frame.data.fill(0);
    for (const v of vertices) {
      const [x,y,z] = v.p, [nx,ny,nz] = v.n;
      const forward = c*z - s*x;
      v.z = .978*forward + .208*y;
      const scale = 182 / (1-v.z*.13);
      v.x = width/2 + scale*(c*x + s*z);
      v.y = height*.475 - scale*(.978*y - .208*forward);
      const f = c*nz - s*nx, sign = Math.sign(.978*f + .208*ny);
      const X = sign*(c*nx + s*nz), Y = sign*(.978*ny - .208*f), Z = sign*(.978*f + .208*ny);
      v.light = .47 + .62*Math.max(0, -.52*X+.77*Y+.37*Z) + .2*Z + .12*Y;
      v.gloss = v.material[3]*(Math.max(0, -.39*X+.57*Y+.72*Z)**20 + .38*(1-Z)**3 +
        .55*Math.max(0, .83*X+.47*Y+.3*Z)**12);
    }
    for (const [a,b,c] of faces) triangle(vertices[a],vertices[b],vertices[c]);
    context.putImageData(frame, 0, 0);
  }

  const reduced = matchMedia("(prefers-reduced-motion: reduce)");
  paused = reduced.matches;
  function tick(now) {
    if (now - last >= 1000/24) {
      angle += .00024 * Math.min(100, now-last);
      last = now;
      draw();
    }
    timer = requestAnimationFrame(tick);
  }
  function update() {
    cancelAnimationFrame(timer);
    spin.title = paused ? "Rotate model" : "Pause rotation";
    spin.setAttribute("aria-label", spin.title);
    spin.innerHTML = '<svg width="14" height="14" viewBox="0 0 16 16" fill="currentColor"><path d="' +
      (paused ? "M4 2L14 8L4 14Z" : "M4 2H7V14H4ZM9 2H12V14H9Z") + '"/></svg>';
    if (!key || !visible || document.hidden) return;
    draw();
    last = performance.now();
    if (!paused && drag == null) timer = requestAnimationFrame(tick);
  }
  spin.onclick = () => { paused = !paused; update(); };
  canvas.onpointerdown = e => { canvas.setPointerCapture(e.pointerId); drag = e.clientX; update(); };
  canvas.onpointermove = e => {
    if (drag == null) return;
    angle += (e.clientX-drag)*.018;
    drag = e.clientX;
    draw();
  };
  canvas.onlostpointercapture = () => { drag = null; update(); };
  document.addEventListener("visibilitychange", update);
  reduced.addEventListener?.("change", () => { paused = reduced.matches; update(); });
  if (window.IntersectionObserver) new IntersectionObserver(([entry]) => {
    visible = entry.isIntersecting;
    update();
  }).observe(canvas);
  return (kind, model) => {
    const next = kind ? kind + model : "";
    if (key === next) return;
    key = next;
    vertices.length = faces.length = 0;
    angle = kind === "galaxy" ? -.11 : -.65;
    if (kind === "sony") headphones();
    if (kind === "galaxy") earbuds(model);
    canvas.setAttribute("aria-label", "3D model of " + (model || (kind === "sony" ? "Sony headphones" : "Galaxy Buds")));
    update();
  };
};

// Draw the same imagined shoreline in two different kinds of light.
window.drawLandscape = (canvas, night) => {
  const ctx = canvas.getContext("2d");
  if (!ctx) return;
  const width = 840,
    height = 276,
    sunX = 596,
    sunY = 126,
    horizon = 213,
    tau = 2 * Math.PI;
  canvas.width = width * 2;
  canvas.height = height * 2;
  ctx.scale(2, 2);
  // Use a fixed seed so that changing themes preserves the ridges and stars.
  let state = 1129;
  const rand = () => (state = (Math.imul(state, 1664525) + 1013904223) >>> 0) / 4294967296;
  const color = (day, dark) => (night ? dark : day);
  const grad = (g, cs) => {
    cs.forEach((v, i) => g.addColorStop(i / (cs.length - 1), v));
    return g;
  };
  const sky = (cs, y = 0, end = height) => grad(ctx.createLinearGradient(0, y, 0, end), cs);
  const fill = (paint, x = 0, y = 0, w = width, h = height) => {
    ctx.fillStyle = paint;
    ctx.fillRect(x, y, w, h);
  };
  const circle = (x, y, r, paint) => {
    ctx.fillStyle = paint;
    ctx.beginPath();
    ctx.arc(x, y, r, 0, tau);
    ctx.fill();
  };
  const light = (x, y, r, cs) => fill(grad(ctx.createRadialGradient(x, y, 0, x, y, r), cs));
  fill(
    sky(
      color(
        ["#ae9a96", "#d79d88", "#e9ad81", "#f6cb96", "#df9272"],
        ["#14152e", "#323166", "#655299", "#c684a9", "#6c5d9c"],
      ),
      0,
      horizon + 42,
    ),
  );
  light(sunX, sunY, 304, color(["#ffe5a9", "#ffb478a8", "#fd916300"], ["#b6cbff", "#936ffa87", "#846ae000"]));
  for (let i = 0; i < 420; i++) {
    let x = rand() * width,
      y = rand() * 204;
    ctx.globalAlpha = rand() * (night ? 0.82 : 0.68);
    circle(x, y, 0.16 + rand() ** 4 * 0.92, "#fff4de");
  }
  ctx.globalAlpha = 1;
  // Fine arcs, tiny bright satellites and a few long-exposure stars.
  for (const [r, ry, ang] of [
    [219, 56, -0.28],
    [254, 83, -0.28],
    [174, 174, 0],
  ]) {
    ctx.beginPath();
    ctx.ellipse(sunX, sunY, r, ry, ang, 0, tau);
    ctx.strokeStyle = color("#ffebc989", "#dad6ff73");
    ctx.lineWidth = 0.65;
    ctx.stroke();
  }
  for (const [x, y, r] of [
    [411, 69, 5],
    [749, 48, 4],
    [366, 128, 2.5],
    [680, 22, 2],
    [785, 118, 4.5],
    [464, 30, 2.5],
  ]) {
    light(x, y, r * 2.7, ["#fff4d555", "#fffae900"]);
    ctx.beginPath();
    ctx.moveTo(x - r, y);
    ctx.lineTo(x - 0.6, y - 0.7);
    ctx.lineTo(x, y - 1.55 * r);
    ctx.lineTo(x + 0.6, y - 0.7);
    ctx.lineTo(x + r, y);
    ctx.lineTo(x + 0.6, y + 0.7);
    ctx.lineTo(x, y + 1.55 * r);
    ctx.lineTo(x - 0.6, y + 0.7);
    ctx.closePath();
    ctx.fillStyle = "#fff4dd";
    ctx.fill();
  }
  circle(
    787,
    62,
    12,
    grad(
      ctx.createRadialGradient(781, 57, 1, 788, 64, 13),
      color(["#ffdbaf", "#c9755c", "#995553"], ["#eddcff", "#8d81cb", "#4b457f"]),
    ),
  );
  circle(383, 155, 3, "#ffebc9");
  // sunX luminous disc with soft limb shading.
  light(sunX, sunY, 164, color(["#ffe4aa", "#ffdeb185", "#ffb47800"], ["#c5cbff", "#c1b4ff80", "#9c88ff00"]));
  circle(sunX, sunY, 103, sky(color(["#ffebba", "#ffe2b3", "#f9bd83"], ["#d9d9ff", "#b7b1fa", "#b18bdc"]), 23, 217));
  ctx.beginPath();
  ctx.arc(sunX, sunY, 108.5, 0, tau);
  ctx.lineWidth = 0.85;
  ctx.strokeStyle = color("#ffe9b790", "#ded5ff8c");
  ctx.stroke();
  // Layered ridgelines, with a few lit edges and haze between them.
  const ridges = color(
    [
      ["#bc7766", "#eeae7d"],
      ["#ac5e50", "#dd8e66"],
      ["#89473f", "#c86c4d"],
      ["#653437", "#964539"],
      ["#4a3136", "#7e3c36"],
    ],
    [
      ["#7663a8", "#c38bc2"],
      ["#5b4c90", "#a075af"],
      ["#403b75", "#78578e"],
      ["#2d2959", "#534578"],
      ["#1b1d40", "#36305d"],
    ],
  );
  for (let j = 0; j < 5; j++) {
    const phase = rand() * 12;
    ctx.beginPath();
    ctx.moveTo(0, height);
    for (let x = 0; x <= width; x++) {
      const d = Math.abs(x - sunX),
        a = x * 0.026 + phase;
      const h =
        (15 * Math.sin(a * 0.72) +
          9 * Math.sin(a * 1.8 + 1) +
          6 * Math.sin(a * 3.4 + 1.5) +
          2 * Math.sin(a * 12) +
          1.2 * Math.sin(a * 23) +
          rand() * 1.4) *
        (0.34 + d / 510);
      const y = 178 + 17 * j - Math.pow(d / 220, 1.65) * (74 - j * 6) + h;
      ctx.lineTo(x, Math.max(7, y));
    }
    ctx.lineTo(width, height);
    ctx.closePath();
    ctx.fillStyle = sky(ridges[j], 70 + j * 19, 234 + j * 9);
    ctx.fill();
    ctx.strokeStyle = color("#fad39972", "#cdb8fa61");
    ctx.lineWidth = 0.65;
    ctx.stroke();
    if (j === 2) {
      fill(sky(color(["#ffc693", "#d88163", "#7e4950"], ["#d3a0d0", "#8575c7", "#30315b"]), horizon, height), 0, horizon, width, height - horizon);
      for (let i = 0; i < 2300; i++) {
        let x = rand() * width,
          y = rand() * (height - horizon),
          k = Math.abs(x - sunX);
        ctx.globalAlpha = 0.1 + rand() * 0.48;
        const ref = k < (12 + rand() * 58) * (1 + y / 85);
        fill(
          ref ? color("#fff0bb", "#e5d8ff") : color("#833b3e", "#393064"),
          x,
          horizon + y,
          rand() * (2 + y * 0.25) + 1,
          rand() * 0.8 + 0.12,
        );
      }
      ctx.globalAlpha = 1;
    }
  }
  // Leave the left side calm enough for text.
  fill(
    grad(
      ctx.createLinearGradient(70, 0, 505, 0),
      color(
        ["#e7c5a9", "#e7c4a9fa", "#ebc3a5d9", "#eec5a770", "#eac09900"],
        ["#24243d", "#252540fa", "#2a2949e6", "#29284b83", "#26244000"],
      ),
    ),
  );
  const data = ctx.getImageData(0, 0, width * 2, height * 2);
  for (let i = 0; i < data.data.length; i += 4) {
    let v = (rand() + rand() - 1) * (night ? 9 : 11);
    for (let c = 0; c < 3; c++) data.data[i + c] += v;
  }
  ctx.putImageData(data, 0, 0);
};
