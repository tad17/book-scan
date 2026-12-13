// Minimal JSON client. All calls are same-origin: in development the Nue dev
// server proxies /api/ to the Go backend.

export async function getJSON(url) {
  const res = await fetch(url, { headers: { accept: 'application/json' } })
  if (!res.ok) throw new Error(await errorText(res))
  return res.json()
}

export async function postJSON(url, body) {
  const res = await fetch(url, {
    method: 'POST',
    headers: { 'content-type': 'application/json', accept: 'application/json' },
    body: JSON.stringify(body),
  })
  if (!res.ok) throw new Error(await errorText(res))
  return res.status === 204 ? null : res.json()
}

export async function deleteJSON(url) {
  const res = await fetch(url, { method: 'DELETE', headers: { accept: 'application/json' } })
  if (!res.ok) throw new Error(await errorText(res))
  return null
}

async function errorText(res) {
  try {
    const data = await res.json()
    if (data?.error) return data.error
  } catch {}
  return `${res.status} ${res.statusText}`
}
