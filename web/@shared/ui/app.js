// Global controller: theme switch (popover + radios) and nav highlighting.
// Loaded on every page from @shared/ui.

const KEY = 'book-scan:theme'
const root = document.documentElement
const dark = matchMedia('(prefers-color-scheme: dark)')

function stored() {
  try {
    return localStorage.getItem(KEY) || 'dark'
  } catch {
    return 'dark'
  }
}

function apply(mode) {
  const isDark = mode === 'dark' || (mode === 'auto' && dark.matches)
  // color-scheme drives light-dark() in the design tokens.
  root.style.colorScheme = isDark ? 'dark' : 'light'
}

function sync() {
  const mode = stored()
  document.querySelectorAll('input[name="theme"]').forEach(el => {
    el.checked = el.value === mode
  })
}

function markActive() {
  const path = location.pathname.replace(/index\.html$/, '')
  document.querySelectorAll('body > header nav a').forEach(a => {
    if (a.pathname === path) a.setAttribute('aria-current', 'page')
    else a.removeAttribute('aria-current')
  })
}

apply(stored())
sync()
markActive()

document.addEventListener('change', e => {
  const el = e.target
  if (el.name !== 'theme') return
  try {
    localStorage.setItem(KEY, el.value)
  } catch {}
  apply(el.value)
})

dark.addEventListener('change', () => {
  if (stored() === 'auto') apply('auto')
})

document.addEventListener('DOMContentLoaded', () => {
  sync()
  markActive()
})
