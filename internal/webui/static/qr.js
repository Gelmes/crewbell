// Minimal self-contained QR Code SVG generator (ISO/IEC 18004, Byte mode, EC Level L, Versions 1-10).
// Zero external dependencies so Crewbell stays a single offline binary.
(function (global) {
  'use strict';

  // [version, size, totalDataBytes, ecPerBlock, g1Blocks, g1Data, g2Blocks, g2Data, alignCoords]
  const VERSIONS = [
    [1, 21, 19, 7, 1, 19, 0, 0, []],
    [2, 25, 34, 10, 1, 34, 0, 0, [6, 18]],
    [3, 29, 55, 15, 1, 55, 0, 0, [6, 22]],
    [4, 33, 80, 20, 1, 80, 0, 0, [6, 26]],
    [5, 37, 108, 26, 1, 108, 0, 0, [6, 30]],
    [6, 41, 136, 18, 2, 68, 0, 0, [6, 34]],
    [7, 45, 156, 20, 2, 78, 0, 0, [6, 22, 38]],
    [8, 49, 194, 24, 2, 97, 0, 0, [6, 24, 42]],
    [9, 53, 232, 30, 2, 116, 0, 0, [6, 26, 46]],
    [10, 57, 274, 18, 2, 68, 2, 69, [6, 28, 50]],
  ];

  // GF(256) with primitive polynomial x^8 + x^4 + x^3 + x^2 + 1 (0x11d)
  const GF_EXP = new Uint8Array(512);
  const GF_LOG = new Uint8Array(256);
  {
    let x = 1;
    for (let i = 0; i < 255; i++) {
      GF_EXP[i] = x;
      GF_LOG[x] = i;
      x <<= 1;
      if (x & 0x100) x ^= 0x11d;
    }
    for (let i = 255; i < 512; i++) GF_EXP[i] = GF_EXP[i - 255];
  }

  function gfMul(a, b) {
    return a === 0 || b === 0 ? 0 : GF_EXP[GF_LOG[a] + GF_LOG[b]];
  }

  function rsGenerator(degree) {
    let poly = [1];
    for (let i = 0; i < degree; i++) {
      const next = new Array(poly.length + 1).fill(0);
      const factor = GF_EXP[i];
      for (let j = 0; j < poly.length; j++) {
        next[j] ^= poly[j];
        next[j + 1] ^= gfMul(poly[j], factor);
      }
      poly = next;
    }
    return poly;
  }

  function rsRemainder(data, ecLen) {
    const gen = rsGenerator(ecLen);
    const rem = new Uint8Array(ecLen);
    for (let i = 0; i < data.length; i++) {
      const factor = data[i] ^ rem[0];
      for (let j = 0; j < ecLen - 1; j++) rem[j] = rem[j + 1] ^ gfMul(gen[j + 1], factor);
      rem[ecLen - 1] = gfMul(gen[ecLen], factor);
    }
    return rem;
  }

  function encodeData(bytes, spec) {
    const [ver, , capBytes, ecLen, g1B, g1D, g2B, g2D] = spec;
    const bits = [];
    const pushBits = (val, len) => {
      for (let i = len - 1; i >= 0; i--) bits.push((val >>> i) & 1);
    };
    // Byte mode indicator (0100) + length (8 bits for v1-9, 16 bits for v10+)
    pushBits(0x4, 4);
    pushBits(bytes.length, ver >= 10 ? 16 : 8);
    for (const b of bytes) pushBits(b, 8);
    const capBits = capBytes * 8;
    const term = Math.min(4, capBits - bits.length);
    pushBits(0, term);
    while (bits.length % 8 !== 0) bits.push(0);
    const padBytes = [0xec, 0x11];
    let p = 0;
    while (bits.length < capBits) {
      pushBits(padBytes[p % 2], 8);
      p++;
    }
    const cw = new Uint8Array(capBytes);
    for (let i = 0; i < capBytes; i++) {
      let v = 0;
      for (let b = 0; b < 8; b++) v = (v << 1) | bits[i * 8 + b];
      cw[i] = v;
    }

    // Split into RS blocks and interleave
    const dataBlocks = [];
    const ecBlocks = [];
    let off = 0;
    for (let i = 0; i < g1B; i++) {
      const blk = cw.slice(off, off + g1D);
      off += g1D;
      dataBlocks.push(blk);
      ecBlocks.push(rsRemainder(blk, ecLen));
    }
    for (let i = 0; i < g2B; i++) {
      const blk = cw.slice(off, off + g2D);
      off += g2D;
      dataBlocks.push(blk);
      ecBlocks.push(rsRemainder(blk, ecLen));
    }

    const out = [];
    const maxData = Math.max(g1D, g2D);
    for (let i = 0; i < maxData; i++) {
      for (const blk of dataBlocks) if (i < blk.length) out.push(blk[i]);
    }
    for (let i = 0; i < ecLen; i++) {
      for (const blk of ecBlocks) out.push(blk[i]);
    }
    return out;
  }

  function bchFormat(mask) {
    // EC level L = 01 (2 bits) + 3-bit mask
    const data = (0x1 << 3) | (mask & 0x7);
    let rem = data << 10;
    for (let i = 4; i >= 0; i--) {
      if ((rem >>> (i + 10)) & 1) rem ^= 0x537 << i;
    }
    return ((data << 10) | rem) ^ 0x5412;
  }

  function bchVersion(ver) {
    let rem = ver << 12;
    for (let i = 5; i >= 0; i--) {
      if ((rem >>> (i + 12)) & 1) rem ^= 0x1f25 << i;
    }
    return (ver << 12) | rem;
  }

  function buildMatrix(text) {
    const bytes = new TextEncoder().encode(String(text));
    const spec = VERSIONS.find((v) => {
      const overhead = v[0] >= 10 ? 3 : 2;
      return bytes.length + overhead <= v[2];
    });
    if (!spec) throw new Error('QR payload too long');
    const [ver, size, , , , , , , align] = spec;
    const codewords = encodeData(bytes, spec);

    const grid = Array.from({ length: size }, () => new Uint8Array(size));
    const func = Array.from({ length: size }, () => new Uint8Array(size));
    const setFunc = (r, c, dark) => {
      if (r < 0 || c < 0 || r >= size || c >= size) return;
      grid[r][c] = dark ? 1 : 0;
      func[r][c] = 1;
    };

    // Finder patterns + separators
    const drawFinder = (tr, tc) => {
      for (let dr = -1; dr <= 7; dr++) {
        for (let dc = -1; dc <= 7; dc++) {
          const r = tr + dr;
          const c = tc + dc;
          if (r < 0 || c < 0 || r >= size || c >= size) continue;
          const inOuter = dr >= 0 && dr <= 6 && dc >= 0 && dc <= 6;
          const dark = inOuter && (
            dr === 0 || dr === 6 || dc === 0 || dc === 6 ||
            (dr >= 2 && dr <= 4 && dc >= 2 && dc <= 4)
          );
          setFunc(r, c, dark);
        }
      }
    };
    drawFinder(0, 0);
    drawFinder(0, size - 7);
    drawFinder(size - 7, 0);

    // Timing patterns
    for (let i = 8; i < size - 8; i++) {
      setFunc(6, i, i % 2 === 0);
      setFunc(i, 6, i % 2 === 0);
    }

    // Alignment patterns
    for (const r of align) {
      for (const c of align) {
        if (func[r][c]) continue;
        for (let dr = -2; dr <= 2; dr++) {
          for (let dc = -2; dc <= 2; dc++) {
            const dark = Math.max(Math.abs(dr), Math.abs(dc)) !== 1;
            setFunc(r + dr, c + dc, dark);
          }
        }
      }
    }

    // Dark module & reserve format info areas
    setFunc(size - 8, 8, true);
    for (let i = 0; i < 9; i++) {
      if (i !== 6) {
        if (!func[8][i]) setFunc(8, i, false);
        if (!func[i][8]) setFunc(i, 8, false);
      }
    }
    for (let i = 0; i < 8; i++) {
      setFunc(8, size - 1 - i, false);
      if (i < 7) setFunc(size - 1 - i, 8, false);
    }

    // Version info for v7+
    if (ver >= 7) {
      const vbits = bchVersion(ver);
      for (let i = 0; i < 18; i++) {
        const bit = ((vbits >>> i) & 1) === 1;
        const r = Math.floor(i / 3);
        const c = size - 11 + (i % 3);
        setFunc(r, c, bit);
        setFunc(c, r, bit);
      }
    }

    // Place data bits in zigzag columns
    const allBits = [];
    for (const b of codewords) {
      for (let i = 7; i >= 0; i--) allBits.push((b >>> i) & 1);
    }
    let bitIdx = 0;
    for (let right = size - 1; right >= 1; right -= 2) {
      if (right === 6) right = 5;
      const upward = ((right + 1) & 2) === 0;
      for (let step = 0; step < size; step++) {
        const r = upward ? size - 1 - step : step;
        for (let dx = 0; dx < 2; dx++) {
          const c = right - dx;
          if (func[r][c]) continue;
          grid[r][c] = bitIdx < allBits.length ? allBits[bitIdx++] : 0;
        }
      }
    }

    // Apply mask 0 ((r + c) % 2 === 0) and write format bits
    const mask = 0;
    for (let r = 0; r < size; r++) {
      for (let c = 0; c < size; c++) {
        if (!func[r][c] && (r + c) % 2 === 0) grid[r][c] ^= 1;
      }
    }
    const fbits = bchFormat(mask);
    for (let i = 0; i <= 5; i++) grid[8][i] = (fbits >>> i) & 1;
    grid[8][7] = (fbits >>> 6) & 1;
    grid[8][8] = (fbits >>> 7) & 1;
    grid[7][8] = (fbits >>> 8) & 1;
    for (let i = 9; i < 15; i++) grid[14 - i][8] = (fbits >>> i) & 1;
    for (let i = 0; i < 8; i++) grid[8][size - 1 - i] = (fbits >>> i) & 1;
    for (let i = 8; i < 15; i++) grid[size - 15 + i][8] = (fbits >>> i) & 1;

    return grid;
  }

  function renderQRSVG(text, pxSize = 188) {
    const grid = buildMatrix(text);
    const n = grid.length;
    const quiet = 4;
    const dim = n + quiet * 2;
    let d = '';
    for (let r = 0; r < n; r++) {
      for (let c = 0; c < n; c++) {
        if (grid[r][c]) d += `M${c + quiet},${r + quiet}h1v1h-1z`;
      }
    }
    return `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 ${dim} ${dim}" width="${pxSize}" height="${pxSize}" shape-rendering="crispEdges" role="img" aria-label="Pairing QR code">` +
      `<rect width="${dim}" height="${dim}" fill="#ffffff"/>` +
      `<path d="${d}" fill="#141413"/></svg>`;
  }

  global.CrewbellQR = { buildMatrix, renderQRSVG };
})(typeof window !== 'undefined' ? window : globalThis);
