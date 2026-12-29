// Runs before the first paint so that "system" does not flash.
(() => {
  const h = document.documentElement
  if (h.dataset.themePref !== 'system') return
  const m = matchMedia('(prefers-color-scheme: dark)')
  const set = () => { const t = m.matches ? 'dark' : 'light'; h.dataset.theme = t; h.style.colorScheme = t }
  set(); m.addEventListener('change', set)
})()
