// Usado no site: o banco roda aqui mesmo, em WebAssembly.
const pronto = (async () => {
  const go = new Go()
  const { instance } = await WebAssembly.instantiateStreaming(fetch('minidb.wasm'), go.importObject)
  go.run(instance)
})()

export async function chamar(nome, corpo = {}) {
  await pronto
  return JSON.parse(globalThis.minidb(nome, JSON.stringify(corpo)))
}
