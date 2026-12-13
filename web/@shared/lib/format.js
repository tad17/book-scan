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
