import { chamar } from './api.js'

const $ = (s, raiz = document) => raiz.querySelector(s)
const el = (tag, props = {}, ...filhos) => {
  const e = Object.assign(document.createElement(tag), props)
  e.append(...filhos)
  return e
}
const num = (n) => n.toLocaleString('pt-BR')
const formas = [...document.querySelectorAll('.sessao')]
let vistos = new Set()
let espaco = 0
let escolhido = 0 // 0: a primeira tabela

const EXEMPLO_A = `UPDATE peixe SET preco = 30 WHERE id = 1;
SELECT id, nome, preco FROM peixe WHERE id <= 5;`
const EXEMPLO_B = `BEGIN;
SELECT id, nome, preco FROM peixe WHERE id = 1;`

function exemplo() {
  const nomes = ['tambaqui', 'pirarucu', 'jaraqui', 'matrinxã', 'tucunaré', 'pacu', 'curimatã']
  const linhas = Array.from({ length: 240 }, (_, i) => `(${i + 1}, '${nomes[i % 7]} ${i + 1}', ${10 + (i * 7) % 40}.5, TRUE)`)
  return `CREATE TABLE peixe (id INT PRIMARY KEY, nome TEXT, preco FLOAT, fresco BOOL);
CREATE INDEX peixe_nome ON peixe (nome);
INSERT INTO peixe VALUES ${linhas.join(', ')};`
}

function avisar(texto, erro = false) {
  $('#aviso').textContent = texto
  $('#aviso').className = erro ? 'erro' : ''
}

const tabela = (colunas, linhas) => [
  el('thead', {}, el('tr', {}, ...colunas.map((c) => el('th', { scope: 'col' }, c)))),
  el('tbody', {}, ...linhas),
]

async function executar(forma, sql) {
  const r = await chamar('exec', { sessao: forma.dataset.sessao, sql })
  const saida = $('.saida', forma)
  saida.replaceChildren(...(r.resultados ?? []).map((x) => {
    if (!x.colunas) return el('p', {}, x.mensagem)
    const t = el('table', {}, ...tabela(x.colunas, x.linhas.map((l) => el('tr', {}, ...l.map((v) => el('td', { className: v === null ? 'nulo' : '' }, v ?? 'NULL'))))))
    const resto = x.total > x.linhas.length ? `Mostrando ${num(x.linhas.length)} de ${num(x.total)} linhas.` : `${num(x.total)} ${x.total === 1 ? 'linha' : 'linhas'}`
    return el('div', {}, t, el('p', {}, resto))
  }))
  if (r.erro) saida.append(el('p', { className: 'erro' }, r.erro))
  await atualizar()
  return !r.erro
}

function desenharArvore(e) {
  const caixa = $('#arvore')
  const niveis = Map.groupBy(e.nos, (n) => n.nivel)
  const porPagina = new Map()
  caixa.replaceChildren(...[...niveis.values()].map((nos) => el('div', { className: 'nivel' }, ...nos.map((n) => {
    const rotulo = (k) => k.ts === undefined ? `≥ ${k.chave}` : `${k.chave} @${k.ts}`
    const itens = n.chaves.length <= 6
      ? n.chaves.map((k) => el('li', { title: rotulo(k) }, rotulo(k)))
      : [...n.chaves.slice(0, 3).map((k) => el('li', { title: rotulo(k) }, rotulo(k))), el('li', { className: 'meio' }, `mais ${num(n.chaves.length - 5)}`), ...n.chaves.slice(-2).map((k) => el('li', { title: rotulo(k) }, rotulo(k)))]
    const cheio = Math.round((100 * n.usado) / e.capacidade)
    const no = el('div', { className: `no${vistos.has(n.pagina) ? '' : ' nova'}` }, el('strong', {}, el('span', {}, `Página ${n.pagina}`), el('span', {}, `${cheio}%`)), el('ul', {}, ...itens))
    no.style.setProperty('--cheio', `${cheio}%`)
    porPagina.set(n.pagina, no)
    return no
  }))))
  vistos = new Set(porPagina.keys())

  const svg = document.createElementNS('http://www.w3.org/2000/svg', 'svg')
  const base = caixa.getBoundingClientRect()
  const traco = (d, classe) => {
    const p = document.createElementNS(svg.namespaceURI, 'path')
    p.setAttribute('d', d)
    if (classe) p.setAttribute('class', classe)
    svg.append(p)
  }
  for (const n of e.nos) {
    const de = porPagina.get(n.pagina).getBoundingClientRect()
    n.filhos.forEach((f, i) => {
      const no = porPagina.get(f)
      if (!no) return
      const ate = no.getBoundingClientRect()
      const x1 = de.left - base.left + (de.width * (i + 1)) / (n.filhos.length + 1)
      const y1 = de.bottom - base.top, x2 = ate.left - base.left + ate.width / 2, y2 = ate.top - base.top
      traco(`M${x1} ${y1}C${x1} ${y1 + 24} ${x2} ${y2 - 24} ${x2} ${y2}`)
    })
    const irma = porPagina.get(n.proxima)
    if (n.folha && irma) {
      const y = de.top - base.top + 16
      traco(`M${de.right - base.left} ${y}H${irma.getBoundingClientRect().left - base.left}`, 'irma')
    }
  }
  caixa.append(svg)
  const folhas = e.nos.filter((n) => n.folha).length
  $('#resumo-arvore').textContent = e.nos.length === 0
    ? 'Esta árvore ainda está vazia.'
    : `${e.nos.length === 1 ? 'Uma página de 4 KB, que é raiz e folha.' : `${num(e.nos.length)}${e.maisNos ? ' primeiras' : ''} páginas de 4 KB, das quais ${num(folhas)} são folhas.`} O amarelo mostra quanto de cada página está ocupado; a linha tracejada liga cada folha à seguinte.`
}

function desenharVersoes(e) {
  // A versão visível para um snapshot é a primeira, da mais nova à mais velha, com commit <= snapshot.
  const abertas = Object.entries(e.sessoes).filter(([, s]) => s.aberta)
  const achou = new Set()
  const linhas = e.versoes.map((v) => {
    const quem = abertas.filter(([nome, s]) => {
      const id = `${nome}\n${v.chave}`
      if (v.ts > s.snapshot || achou.has(id)) return false
      achou.add(id)
      return true
    })
    return el('tr', { className: v.viva ? '' : 'morta' },
      el('td', {}, String(v.ts)), el('td', {}, v.chave), el('td', {}, v.viva ? v.linha : 'apagada'),
      el('td', {}, ...quem.map(([nome]) => el('span', { className: `ve ${nome.toLowerCase()}` }, nome))))
  })
  $('#versoes').replaceChildren(...tabela(['Commit', 'Chave', 'Conteúdo', 'Quem vê'], linhas))
  if (e.maisVersoes) $('#versoes').append(el('caption', {}, `Só as ${num(e.versoes.length)} primeiras versões.`))
}

function desenharWal(e) {
  $('#resumo-wal').textContent = e.walTotal === 0
    ? 'Vazio: tudo já está no arquivo de dados.'
    : `${num(e.walTotal)} registros, ${num(e.walBytes)} bytes. Um commit só vale quando o registro COMMIT chega ao disco.${e.walTotal > e.wal.length ? ` Mostrando os últimos ${num(e.wal.length)}.` : ''}`
  $('#wal').replaceChildren(...tabela(['LSN', 'Transação', 'Registro', 'Detalhe'], e.wal.toReversed().map((r) => el('tr', {},
    el('td', {}, String(r.lsn)), el('td', {}, String(r.tx)), el('td', {}, r.tipo),
    el('td', {}, r.espaco ? `${r.apaga ? 'apaga' : 'grava'} ${r.espaco} ${r.chave}` : r.ts ? `commit ${r.ts}` : '')))))
}

async function atualizar() {
  const e = await chamar('estado', { espaco: escolhido })
  if (e.erro) return avisar(e.erro, true)
  if (e.espaco !== espaco) vistos = new Set()
  espaco = e.espaco
  $('#espaco').replaceChildren(...e.espacos.map((s) => el('option', { value: s.id, selected: s.id === espaco }, s.tipo === 'catálogo' ? 'catálogo' : `${s.nome} (${s.tipo})`)))
  $('[data-op=matar]').hidden = !e.memoria
  $('#onde').textContent = e.memoria ? 'O banco vive só nesta página e some ao recarregar.' : 'As mudanças são gravadas no arquivo aberto.'
  $('#exemplo').hidden = e.espacos.length > 1
  for (const f of formas) {
    const s = e.sessoes[f.dataset.sessao]
    $('.tx', f).textContent = s.aberta ? `transação ${s.tx}, vê até o commit ${s.snapshot}` : 'sem transação aberta'
  }
  desenharArvore(e)
  desenharVersoes(e)
  desenharWal(e)
}

for (const f of formas) {
  const campo = $('textarea', f)
  f.addEventListener('submit', (ev) => { ev.preventDefault(); executar(f, campo.value) })
  campo.addEventListener('keydown', (ev) => { if (ev.key === 'Enter' && (ev.ctrlKey || ev.metaKey)) { ev.preventDefault(); f.requestSubmit() } })
  for (const b of f.querySelectorAll('[data-sql]')) b.addEventListener('click', () => executar(f, b.dataset.sql))
}
for (const b of document.querySelectorAll('[data-op]')) b.addEventListener('click', async () => {
  const r = await chamar(b.dataset.op)
  avisar(r.erro ?? r.mensagem, Boolean(r.erro))
  await atualizar()
})
$('#espaco').addEventListener('change', (ev) => { escolhido = Number(ev.target.value); atualizar() })
$('#exemplo').addEventListener('click', async () => {
  if (!await executar(formas[0], exemplo())) return
  $('textarea', formas[0]).value = EXEMPLO_A
  $('textarea', formas[1]).value = EXEMPLO_B
  avisar('Exemplo pronto. Execute a sessão B, depois a A, e veja na lista de versões quem enxerga cada preço.')
})
try {
  await atualizar()
  $('textarea', formas[0]).value ||= 'CREATE TABLE t (id INT PRIMARY KEY, nome TEXT);\nINSERT INTO t VALUES (1, \'Ana\'), (2, \'Bia\');'
  if ($('#aviso').textContent.startsWith('Carregando')) avisar('Pronto. Carregue o exemplo ou escreva o seu SQL. Ctrl+Enter executa.')
} catch (erro) {
  avisar(`Não foi possível carregar o banco: ${erro.message}`, true)
}
