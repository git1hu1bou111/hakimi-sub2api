import { readFileSync } from 'node:fs'
import { createRequire } from 'node:module'
import { resolve } from 'node:path'
import { execFileSync } from 'node:child_process'
import type { Plugin, ResolvedConfig } from 'vite'

/** Reject reused node_modules that do not match the committed i18n dependencies. */
export function verifyI18nDependencies(root: string): void {
  const manifestPath = resolve(root, 'package.json')
  const manifest = JSON.parse(readFileSync(manifestPath, 'utf8'))
  const lock = readFileSync(resolve(root, 'pnpm-lock.yaml'), 'utf8')
  const requireFromApp = createRequire(manifestPath)

  function lockedVersion(name: string, section: 'dependencies' | 'devDependencies'): string {
    const escaped = name.replace(/[.*+?^${}()|[\]\\]/g, '\\$&')
    // The repository uses pnpm's v9, single-importer lock format. Fail closed
    // when its layout changes instead of silently trusting a stale install.
    const entries = Array.from(lock.matchAll(new RegExp(
      `^      ['"]?${escaped}['"]?:\\n        specifier: ([^\\n]+)\\n        version: ['"]?([^'"\\n]+)`, 'gm',
    )))
    if (entries.length !== 1 || entries[0][1] !== manifest[section]?.[name]) {
      throw new Error(`i18n build: package.json and pnpm-lock.yaml disagree for ${name}; run pnpm install --frozen-lockfile`)
    }
    const version = entries[0][2].split('(')[0]
    if (!/^\d+\.\d+\.\d+(?:-[\w.-]+)?$/.test(version)) {
      throw new Error(`i18n build: unsupported locked version for ${name}: ${version}`)
    }
    return version
  }

  const runtimeVersion = lockedVersion('vue-i18n', 'dependencies')
  const compilerVersion = lockedVersion('@intlify/message-compiler', 'devDependencies')
  function checkedPackage(name: string, requireFrom: NodeRequire, expected: string): string {
    const filename = requireFrom.resolve(`${name}/package.json`)
    const actual = JSON.parse(readFileSync(filename, 'utf8')).version
    if (actual !== expected) {
      throw new Error(`i18n build: ${name} is installed as ${actual}, lock requires ${expected}; reinstall with pnpm install --frozen-lockfile`)
    }
    return filename
  }
  const runtime = checkedPackage('vue-i18n', requireFromApp, runtimeVersion)
  const core = checkedPackage('@intlify/core-base', createRequire(runtime), runtimeVersion)
  checkedPackage('@intlify/message-compiler', createRequire(core), compilerVersion)
  checkedPackage('@intlify/message-compiler', requireFromApp, compilerVersion)
}

/** Run for direct `vite build` calls too, not only the package.json build script. */
export function i18nBuildChecks(): Plugin {
  let config: ResolvedConfig
  let wroteBundle = false
  return {
    name: 'verify-i18n-production-runtime',
    apply: 'build',
    configResolved(value) { config = value },
    buildStart() { verifyI18nDependencies(config.root) },
    writeBundle() { wroteBundle = true },
    closeBundle() {
      if (!wroteBundle) return
      execFileSync(process.execPath, [
        '--experimental-vm-modules',
        resolve(config.root, 'scripts/check-i18n-bundle.mjs'),
        resolve(config.root, config.build.outDir),
      ], { stdio: 'inherit' })
    },
  }
}
