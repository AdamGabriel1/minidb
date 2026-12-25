// Usado por "minidb studio": fala com o servidor local.
export async function chamar(nome, corpo = {}) {
  const r = await fetch(`api/${nome}`, { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify(corpo) })
  return r.json()
}
