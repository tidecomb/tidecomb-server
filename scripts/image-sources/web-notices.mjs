// Copies the license files of the dashboard's production dependencies, which
// vite builds into the binary. Fails if a package ships none.
//
//     node web-notices.mjs <web dir> <output dir>
import fs from 'node:fs'
import path from 'node:path'

const [web, out] = process.argv.slice(2)
const lock = JSON.parse(fs.readFileSync(path.join(web, 'package-lock.json'), 'utf8'))
let count = 0
for (const [key, pkg] of Object.entries(lock.packages)) {
  if (!key || pkg.dev) continue
  const name = key.replace(/^.*node_modules\//, '')
  const dir = path.join(web, key)
  const files = fs.readdirSync(dir).filter((f) => /^(licen[cs]e|copying|notice)/i.test(f))
  if (files.length === 0) {
    console.error(`${name}: no license file`)
    process.exit(1)
  }
  const target = path.join(out, `${name.replace('/', '_')}-${pkg.version}`)
  fs.mkdirSync(target, { recursive: true })
  for (const f of files) fs.copyFileSync(path.join(dir, f), path.join(target, f))
  count++
}
if (count === 0) {
  console.error('no production packages found')
  process.exit(1)
}
console.log(`notices for ${count} web packages`)
