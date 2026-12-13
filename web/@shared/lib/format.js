const numberFormat = new Intl.NumberFormat('ru-RU')

export function num(value) {
  if (value == null) return '—'
  return numberFormat.format(value)
}

export function bytes(value) {
  if (!value) return '0 Б'

  const units = ['Б', 'КБ', 'МБ', 'ГБ', 'ТБ']
  let n = value
  let i = 0
  while (n >= 1024 && i < units.length - 1) {
    n /= 1024
    i++
  }
  return `${n < 10 && i > 0 ? n.toFixed(1) : Math.round(n)} ${units[i]}`
}

export function duration(ms) {
  if (!ms) return '0 с'

  const total = Math.round(ms / 1000)
  const hours = Math.floor(total / 3600)
  const minutes = Math.floor((total % 3600) / 60)
  const seconds = total % 60

  if (hours) return `${hours} ч ${minutes} мин`
  if (minutes) return `${minutes} мин ${seconds} с`
  return `${seconds} с`
}

export function plural(n, one, few, many) {
  const abs = Math.abs(n) % 100
  const last = abs % 10
  if (abs > 10 && abs < 20) return many
  if (last === 1) return one
  if (last >= 2 && last <= 4) return few
  return many
}
