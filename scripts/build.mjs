#!/usr/bin/env node
/**
 * 构建脚本：生成 Workers 运行时资产并把 Go 代码编译为 WebAssembly。
 *
 * 流程：
 *   1. 优先使用 TinyGo 构建（产物约 1.2MB，gzip 后约 460KB，冷启动更快；需要 Go 1.26~1.27 与 TinyGo 0.45+）；
 *      本机没有 TinyGo 时，在 Linux x64 环境（含 Cloudflare Workers Builds 构建机）会自动下载到 .tools/tinygo；
 *   2. 没有 TinyGo / TinyGo 构建失败时自动回退到标准 Go 构建（GOOS=js GOARCH=wasm，gzip 后约 2.8MB）；
 *   3. 使用 workers-assets-gen 生成 build/worker.mjs、build/wasm_exec.js、build/runtime.mjs。
 *
 * 环境变量：
 *   USE_TINYGO=0      跳过 TinyGo，强制使用标准 Go 构建
 *   TINYGO_BIN=/path  指定 tinygo 可执行文件路径
 */

import { spawnSync } from 'node:child_process';
import { existsSync, mkdirSync, readFileSync, rmSync, writeFileSync } from 'node:fs';
import { dirname, join, resolve } from 'node:path';
import { fileURLToPath } from 'node:url';

const ROOT = resolve(dirname(fileURLToPath(import.meta.url)), '..');
const BUILD_DIR = join(ROOT, 'build');
const TINYGO_VERSION = '0.45.0';
const TINYGO_URL = `https://github.com/tinygo-org/tinygo/releases/download/v${TINYGO_VERSION}/tinygo${TINYGO_VERSION}.linux-amd64.tar.gz`;

function run(cmd, args, env = {}) {
  const res = spawnSync(cmd, args, {
    cwd: ROOT,
    stdio: 'inherit',
    env: { ...process.env, ...env },
  });
  if (res.error) throw res.error;
  if (res.status !== 0) {
    throw new Error(`${cmd} ${args.join(' ')} exited with code ${res.status}`);
  }
}

function commandWorks(cmd, args) {
  const res = spawnSync(cmd, args, { cwd: ROOT, stdio: 'ignore' });
  return !res.error && res.status === 0;
}

function ensureTinyGo() {
  if (process.env.USE_TINYGO === '0' || process.env.USE_TINYGO === 'false') {
    return null;
  }
  const explicit = process.env.TINYGO_BIN;
  if (explicit && existsSync(explicit) && commandWorks(explicit, ['version'])) {
    return explicit;
  }
  if (commandWorks('tinygo', ['version'])) {
    return 'tinygo';
  }
  // 仅 Linux x64 自动下载（Cloudflare Workers Builds 即 Ubuntu x64）
  if (process.platform !== 'linux' || process.arch !== 'x64') {
    return null;
  }
  const toolsDir = join(ROOT, '.tools');
  const tinygoDir = join(toolsDir, `tinygo-${TINYGO_VERSION}`);
  const bin = join(tinygoDir, 'bin', 'tinygo');
  if (existsSync(bin) && commandWorks(bin, ['version'])) {
    return bin;
  }
  try {
    console.log(`[build] 未检测到 TinyGo，正在下载 TinyGo ${TINYGO_VERSION}（约 180MB，仅首次）...`);
    mkdirSync(toolsDir, { recursive: true });
    const tgz = join(toolsDir, `tinygo-${TINYGO_VERSION}.tar.gz`);
    run('curl', ['-fsSL', '--retry', '2', '-o', tgz, TINYGO_URL]);
    rmSync(tinygoDir, { recursive: true, force: true });
    mkdirSync(tinygoDir, { recursive: true });
    run('tar', ['-xzf', tgz, '-C', tinygoDir, '--strip-components=1']);
    rmSync(tgz, { force: true });
    if (existsSync(bin) && commandWorks(bin, ['version'])) {
      console.log(`[build] TinyGo 已安装到 ${tinygoDir}`);
      return bin;
    }
  } catch (err) {
    console.warn(`[build] TinyGo 自动安装失败，将使用标准 Go 构建: ${err.message}`);
  }
  return null;
}

// TinyGo 0.45+ 运行时会导入 gojs.runtime.walltime，但 workers-go 内置的 wasm_exec.js 尚未包含，
// 这里在构建后按需补上（函数签名与 TinyGo 官方 targets/wasm_exec.js 一致）。
function patchWasmExecForTinyGo() {
  const file = join(BUILD_DIR, 'wasm_exec.js');
  if (!existsSync(file)) return;
  let text = readFileSync(file, 'utf8');
  if (text.includes('"runtime.walltime"')) return;
  const anchor = text.indexOf('// func getRandomData');
  if (anchor < 0) {
    console.warn('[build] 未找到 wasm_exec.js 插入位置，跳过 runtime.walltime 补丁');
    return;
  }
  const added = '"runtime.walltime": () => BigInt(Date.now()) * 1000000n,\n\n\t\t\t\t\t';
  text = text.slice(0, anchor) + added + text.slice(anchor);
  writeFileSync(file, text);
  console.log('[build] 已为 wasm_exec.js 补充 runtime.walltime 导入（适配 TinyGo 0.45+）');
}

function buildWithTinyGo(tinygo) {
  console.log('[build] 使用 TinyGo 构建（产物更小、冷启动更快）...');
  run(tinygo, ['version']);
  run('go', ['run', 'github.com/syumai/workers-go/cmd/workers-assets-gen', '-mode=tinygo']);
  run(tinygo, ['build', '-o', './build/app.wasm', '-target', 'wasm', '-no-debug', '.']);
  patchWasmExecForTinyGo();
}

function buildWithGo() {
  console.log('[build] 使用标准 Go 工具链构建（GOOS=js GOARCH=wasm）...');
  run('go', ['version']);
  run('go', ['run', 'github.com/syumai/workers-go/cmd/workers-assets-gen', '-mode=go']);
  run('go', ['build', '-trimpath', '-ldflags=-s -w', '-o', './build/app.wasm', '.'], {
    GOOS: 'js',
    GOARCH: 'wasm',
  });
}

function main() {
  mkdirSync(BUILD_DIR, { recursive: true });
  const tinygo = ensureTinyGo();
  let built = false;
  if (tinygo) {
    try {
      buildWithTinyGo(tinygo);
      built = true;
    } catch (err) {
      console.warn(`[build] TinyGo 构建失败，回退到标准 Go 构建: ${err.message}`);
    }
  }
  if (!built) {
    buildWithGo();
  }
  console.log('[build] 完成：build/app.wasm, build/wasm_exec.js, build/runtime.mjs, build/worker.mjs');
}

main();
