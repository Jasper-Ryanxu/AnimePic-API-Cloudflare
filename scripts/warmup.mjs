#!/usr/bin/env node
/**
 * Cloudflare Workers 边缘缓存预热脚本（无第三方依赖，需要 Node.js 18+）
 *
 * 作用：部署完成后，把图库所有图片按加速域名依次请求一遍，
 *       让 Cloudflare 边缘节点（Cache API / 数据中心缓存）提前回源并缓存，用户首次访问即可直接命中缓存。
 *       注意：Cache API 仅在自定义域名或路由上生效，workers.dev 默认子域不缓存。
 *
 * 用法：
 *   node scripts/warmup.mjs https://animepic-api.example.workers.dev
 *   node scripts/warmup.mjs https://animepic-api.example.workers.dev --folder pc --concurrency 8
 *   node scripts/warmup.mjs https://animepic-api.example.workers.dev --limit 20
 *
 * 参数：
 *   --folder auto|pc|pe   要预热的图库，默认 auto（横图 + 竖图）
 *   --concurrency N       并发请求数，默认 6（建议 4~10，太高可能被源站限流）
 *   --limit N             只预热前 N 张（调试用），默认全部
 */

const opts = { base: '', folder: 'auto', concurrency: 6, limit: 0 };

const argv = process.argv.slice(2);
for (let i = 0; i < argv.length; i++) {
  const a = argv[i];
  if (a === '--folder') opts.folder = argv[++i] || 'auto';
  else if (a === '--concurrency') opts.concurrency = Math.max(1, parseInt(argv[++i], 10) || 6);
  else if (a === '--limit') opts.limit = Math.max(0, parseInt(argv[++i], 10) || 0);
  else if (a === '--help' || a === '-h') {
    console.log('用法: node scripts/warmup.mjs https://<加速域名> [--folder auto|pc|pe] [--concurrency 6] [--limit 0]');
    process.exit(0);
  } else if (!a.startsWith('--') && !opts.base) {
    opts.base = a;
  }
}

if (!opts.base || !/^https?:\/\//i.test(opts.base)) {
  console.error('请提供加速域名，例如: node scripts/warmup.mjs https://api.example.com');
  process.exit(1);
}
if (typeof fetch !== 'function') {
  console.error('当前 Node.js 版本过低（需要 18+ 才内置 fetch），请升级 Node 后重试。');
  process.exit(1);
}

const base = opts.base.replace(/\/+$/, '');
const sleep = (ms) => new Promise((r) => setTimeout(r, ms));
const fmtSec = (ms) => `${(ms / 1000).toFixed(2)}s`;
const fmtMB = (bytes) => `${(bytes / 1048576).toFixed(2)}MB`;

async function fetchList() {
  const url = `${base}/api/list?folder=${encodeURIComponent(opts.folder)}`;
  const res = await fetch(url, { headers: { 'user-agent': 'AnimePic-Warmup/1.0' } });
  if (!res.ok) {
    const body = await res.text().catch(() => '');
    throw new Error(`获取图库列表失败: HTTP ${res.status} ${body.slice(0, 200)}`);
  }
  const data = await res.json();
  if (!data || !Array.isArray(data.urls)) {
    throw new Error('图库列表接口返回格式异常');
  }
  return data.urls;
}

async function warmOne(url) {
  const name = url.split('/').pop();
  const t0 = Date.now();
  let lastStatus = 0;
  let lastError = null;
  for (let attempt = 1; attempt <= 2; attempt++) {
    let res;
    try {
      res = await fetch(url, {
        method: 'GET',
        headers: { 'user-agent': 'AnimePic-Warmup/1.0', accept: 'image/*,*/*;q=0.8' },
      });
    } catch (err) {
      lastError = err;
      if (attempt === 1) { await sleep(300); continue; }
      break;
    }
    lastStatus = res.status;
    if (!res.ok) {
      await res.arrayBuffer().catch(() => {});
      if (attempt === 1) { await sleep(300); continue; }
      break;
    }
    // 必须读完整响应体，确保边缘节点已完整缓存
    const buf = await res.arrayBuffer();
    const cache = res.headers.get('eo-cache-status') || '';
    return {
      ok: true,
      url,
      name,
      bytes: buf.byteLength,
      ms: Date.now() - t0,
      cache,
      status: res.status,
    };
  }
  return { ok: false, url, name, ms: Date.now() - t0, status: lastStatus, error: lastError ? lastError.message : `HTTP ${lastStatus}` };
}

async function main() {
  console.log(`加速域名: ${base}`);
  console.log('正在获取图库列表...');
  let urls = await fetchList();
  if (opts.limit > 0) urls = urls.slice(0, opts.limit);

  if (urls.length === 0) {
    console.log('图库为空，无需预热。');
    return;
  }

  console.log(`共 ${urls.length} 张图片，并发 ${opts.concurrency} 开始预热（首次命中会回源，请耐心等待）...\n`);

  const total = urls.length;
  const width = String(total).length;
  let next = 0;
  let done = 0;
  let ok = 0;
  let fail = 0;
  let totalBytes = 0;
  let hit = 0;
  let miss = 0;
  let other = 0;
  const failed = [];
  const started = Date.now();

  async function worker() {
    while (true) {
      const idx = next++;
      if (idx >= total) return;
      const r = await warmOne(urls[idx]);
      done++;
      if (r.ok) {
        ok++;
        totalBytes += r.bytes;
        const c = r.cache.toLowerCase();
        if (c.includes('hit')) hit++;
        else if (c.includes('miss')) miss++;
        else other++;
        console.log(`[${String(done).padStart(width)}/${total}] ${r.name.padEnd(16)} ${String(Math.round(r.bytes / 1024)).padStart(6)}KB ${fmtSec(r.ms).padStart(7)}  ${r.cache || 'edge'}`);
      } else {
        fail++;
        failed.push(`${r.name} (${r.error})`);
        console.log(`[${String(done).padStart(width)}/${total}] ${r.name.padEnd(16)} 失败 ${fmtSec(r.ms).padStart(7)}  ${r.error}`);
      }
    }
  }

  await Promise.all(Array.from({ length: Math.min(opts.concurrency, total) }, () => worker()));

  const cost = Date.now() - started;
  console.log('\n========== 预热完成 ==========');
  console.log(`耗时: ${fmtSec(cost)}`);
  console.log(`成功: ${ok} / ${total}，失败: ${fail}`);
  console.log(`拉取总量: ${fmtMB(totalBytes)}，平均: ${ok ? (totalBytes / ok / 1024).toFixed(0) : 0}KB/张`);
  console.log(`缓存状态: Hit ${hit}，Miss ${miss}${other ? `，其他 ${other}` : ''}`);
  if (failed.length) {
    console.log('\n失败的图片（可重新运行本脚本补齐）:');
    for (const f of failed.slice(0, 30)) console.log(`  - ${f}`);
    if (failed.length > 30) console.log(`  ... 其余 ${failed.length - 30} 张`);
    process.exitCode = 1;
  } else {
    console.log('所有图片已预热完成，用户访问这些图片将直接命中边缘缓存。');
  }
}

main().catch((err) => {
  console.error('预热失败:', err.message || err);
  console.error('请确认：1) 加速域名可访问；2) 已部署包含 /api/list 的新版本。');
  process.exit(1);
});
