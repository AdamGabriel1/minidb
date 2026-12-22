# Arquitetura do minidb

## 1. Visão geral

```
cmd/minidb   REPL
    │
engine       abre, recupera, catálogo, sessões, checkpoint automático
    ├──────── sql     lexer → parser → bind → plan → exec
    │                 (só conhece a interface sql.Storage)
mvcc         transações, conflitos, versões, vacuum, checkpoint
    ├──────── wal     log lógico (transações) + físico (páginas)
btree        uma árvore por tabela, por índice e para o catálogo
    │
pager        páginas de 4 KB, cache LRU, free list, arquivos
```

São três arquivos: `x.db` (dados), `x.db-wal` (log) e `x.db-lock` (exclusividade entre processos).

### Decisões centrais

| Decisão | Consequência |
|---|---|
| **No-steal**: página suja só vai a `x.db` em um checkpoint | `x.db` é sempre a imagem de um checkpoint. A recuperação nunca desfaz nada nele. |
| **Escritas não confirmadas ficam fora das árvores** (memória da transação + WAL) | UNDO é descartar. ROLLBACK não toca páginas. |
| **REDO lógico** com chaves de versão determinísticas | Reaplicar um commit regrava as mesmas chaves: idempotente sem LSN por página. |
| **Imagens completas de página no WAL** antes de um checkpoint | Uma página gravada pela metade é sempre reparável. |
| **Raiz da B+Tree com id fixo** | O diretório de árvores não muda quando uma árvore cresce ou encolhe. |
| **Catálogo como dados MVCC** | `CREATE TABLE` e `CREATE INDEX` são transacionais sem código especial. |

O custo do no-steal é que páginas sujas ocupam memória até o checkpoint, então o cache pode passar do alvo. O excesso é limitado pelo volume do WAL entre checkpoints (4 MB por padrão) mais a maior transação individual.

## 2. Páginas (4096 bytes, little-endian)

### Cabeçalho comum (24 bytes)

| Offset | Tipo | Campo |
|---|---|---|
| 0 | u32 | CRC32-C de `[4:4096]` |
| 4 | u8 | versão do formato (1) |
| 5 | u8 | tipo: 1 meta, 2 livre, 3 folha, 4 interno, 5 overflow |
| 6 | u16 | reservado |
| 8 | u32 | id da própria página (detecta escrita no lugar errado) |
| 12 | u32 | reservado |
| 16 | u64 | número do checkpoint que gravou a página |

### Página 0: meta

| Offset | Tipo | Campo |
|---|---|---|
| 24 | 8 bytes | `MINIDB\0\1` |
| 32 | u32 | tamanho da página |
| 36 | u32 | número de páginas |
| 40 | u32 | cabeça da free list |
| 44 | u32 | tamanho da free list |
| 48 | u32 | raiz da árvore-diretório (espaço → raiz) |
| 56 | u64 | número do checkpoint |
| 64 | u64 | último timestamp de commit |
| 72 | u64 | próximo id de transação |

### Nós da B+Tree

```
24        28         32                                             4096
┌─────────┬──────────┬────────────────┬───────────────┬─────────────┐
│ n (u16) │ link u32 │ slots u16 × n →│ espaço livre  │ ← células   │
└─────────┴──────────┴────────────────┴───────────────┴─────────────┘
```

- `link` é a próxima folha (folhas) ou o filho mais à esquerda (internos).
- Célula de folha: `u16 klen | u32 vlen | chave | valor`. Com o bit 31 de `vlen` ligado, no lugar do valor há o id (u32) da primeira página de overflow.
- Célula de interno: `u16 klen | u32 filho | chave`. O filho `i` contém chaves ≥ chave `i`.
- Página de overflow: `u32 próxima | u32 tamanho | até 4064 bytes`.
- Página livre: `u32 próxima livre`.

**Limites.** Chave de até 768 bytes e célula de folha de até 1008, então toda página comporta ao menos quatro células. Isso garante que dividir por bytes deixa cada metade acima do mínimo de ocupação (um quarto da página).

**Rebalanceamento.** Um nó abaixo do mínimo se funde a um irmão se os dois couberem em uma página; senão, redistribui células com ele. Como as chaves têm tamanho variável, o novo separador pode ser maior que o antigo e estourar o pai. Por isso remoções também podem dividir nós, e inserção e remoção usam o mesmo caminho recursivo.

**`Verify()`** confere ordem e limites das chaves, profundidade uniforme das folhas, cadeia *next leaf*, ocupação mínima e cadeias de overflow. `DB.Verify()` confere ainda que cada página do arquivo tem exatamente um dono e que cada índice corresponde às linhas da tabela.

## 3. Write-Ahead Log

### Cabeçalho do arquivo (32 bytes)

`"MDBWAL\0\1" | u32 página | u32 época | u64 LSN inicial | u32 zero | u32 CRC32-C`

A época muda a cada truncamento, e restos de um log anterior são rejeitados.

### Frame (32 bytes + payload)

| Offset | Tipo | Campo |
|---|---|---|
| 0 | u32 | CRC32-C de `[4:32]` + payload |
| 4 | u32 | tamanho do payload |
| 8 | u64 | LSN (consecutivo) |
| 16 | u64 | transação, ou número do checkpoint |
| 24 | u8 | tipo |
| 28 | u32 | época |

| Tipo | Payload |
|---|---|
| 1 `BEGIN` | (gravado na primeira escrita; transações só de leitura não geram log) |
| 2 `WRITE` | `u32 espaço \| u8 apagar \| u32 klen \| chave \| valor` |
| 3 `COMMIT` | `u64 timestamp \| u32 número de WRITEs` |
| 4 `ABORT` | |
| 5 `PAGE` | `u32 id \| 4096 bytes` |
| 6 `CHECKPOINT` | `u32 número de imagens` |

### Commit

1. Anexa `COMMIT` e faz `fsync` do WAL. **Aqui a transação se torna durável.**
2. Aplica as versões às B+Trees, em memória.
3. Publica o timestamp e libera as chaves. Aqui ela se torna visível, inteira de uma vez.

Uma falha de E/S coloca o banco em estado de falha (`ErrFailed`): depois de um `fsync` que falhou não há como saber o que está no disco. Reabrir recupera pelo WAL.

### Checkpoint

1. Grava no WAL a imagem de cada página suja e o registro `CHECKPOINT`; `fsync` do WAL.
2. Grava as páginas em `x.db`; `fsync`.
3. Trunca o WAL e registra de novo as transações ainda abertas.

| Queda | O que a recuperação faz |
|---|---|
| durante 1 | não há `CHECKPOINT` válido: ignora as imagens e reaplica os commits |
| durante 2 | regrava todas as imagens e conserta páginas parciais |
| durante 3 | repete o passo 2, que é idempotente |

### Recuperação

1. Lê frames até o primeiro inválido (CRC, LSN ou época) e trunca o resto.
2. **REDO físico**: regrava as imagens dos checkpoints completos.
3. **REDO lógico**: reaplica, em ordem, as transações com `COMMIT` posteriores ao último checkpoint.
4. **UNDO**: descarta as que não têm `COMMIT`.
5. Faz um checkpoint e começa com o log vazio.

Se houver um frame válido logo após o inválido, pode ter sido uma queda com escrita fora de ordem ou corrupção de um commit antigo; não dá para distinguir. O banco abre com o prefixo válido, sinaliza `Recovery().Suspicious` e guarda a cauda em `x.db-wal-suspeito`.

## 4. MVCC

Cada versão é uma entrada própria na árvore:

```
chave = esc(chave) | 00 00 | big-endian(^commitTS)      (00 → 00 FF em esc)
valor = 00 | dados       versão viva
        01               tombstone
```

Com o timestamp invertido, a versão mais nova vem primeiro. A versão visível no snapshot `S` é a primeira entrada a partir de `(chave, S)`.

- **Begin**: `snapshot = último timestamp publicado`.
- **Leitura**: escritas próprias, depois a versão visível. Leitores não obtêm trava de transação nem esperam por `fsync`; só tocam o latch da árvore por uma folha de cada vez.
- **Escrita** (*first-updater-wins*): toma posse da chave. Se outra transação a tem, ou se há versão mais nova que o snapshot, a transação é abortada com `ErrWriteConflict`.
- **DDL**: `CREATE INDEX` e escritas concorrentes na mesma tabela conflitam, porque o escritor não conheceria o índice novo.
- **Vacuum**: com `H` = snapshot ativo mais antigo, mantém de cada chave as versões posteriores a `H` e a mais nova até `H` (a menos que seja tombstone). Remove da mais antiga para a mais nova, para que um tombstone nunca suma antes do que ele esconde.

Snapshot Isolation permite **write skew**: duas transações que leem as mesmas linhas e escrevem linhas diferentes podem ambas confirmar.

### Ordem das travas

`commitMu` (quem altera páginas) → `gate` (escritas no WAL × truncamento) → `mu` (estado em memória, nunca durante E/S) → latch da árvore → pager.

## 5. SQL

### Gramática (EBNF)

```ebnf
script       = { ";" } [ statement { ";" { ";" } statement } { ";" } ] ;
statement    = create_table | create_index | insert | select | update | delete
             | "BEGIN" | "COMMIT" | "ROLLBACK"
             | "EXPLAIN" ( select | insert | update | delete ) ;

create_table = "CREATE" "TABLE" ident "(" column_def { "," column_def } ")" ;
column_def   = ident ( "INT" | "TEXT" | "FLOAT" | "BOOL" ) [ "PRIMARY" "KEY" ] ;
create_index = "CREATE" "INDEX" ident "ON" ident "(" ident ")" ;
insert       = "INSERT" "INTO" ident [ "(" names ")" ] "VALUES" row { "," row } ;
row          = "(" literal { "," literal } ")" ;
select       = "SELECT" ( "*" | names ) "FROM" ident [ where ]
               [ "ORDER" "BY" order { "," order } ] [ "LIMIT" digits ] ;
order        = ident [ "ASC" | "DESC" ] ;
update       = "UPDATE" ident "SET" assign { "," assign } [ where ] ;
assign       = ident "=" primary ;
delete       = "DELETE" "FROM" ident [ where ] ;
where        = "WHERE" expr ;
names        = ident { "," ident } ;

expr         = and_expr { "OR" and_expr } ;
and_expr     = comparison { "AND" comparison } ;
comparison   = primary [ ( "=" | "!=" | "<>" | "<" | "<=" | ">" | ">=" ) primary
                       | "IS" [ "NOT" ] "NULL" ] ;
primary      = literal | ident | "(" expr ")" ;

literal      = "NULL" | "TRUE" | "FALSE" | string | [ "+" | "-" ] number ;
string       = "'" { qualquer caractere exceto "'" | "''" } "'" ;
number       = ( digits [ "." [ digits ] ] | "." digits ) [ ( "e" | "E" ) [ "+" | "-" ] digits ] ;
digits       = digit { digit } ;
ident        = ( letra | "_" ) { letra | digit | "_" } ;    (* não reservado *)
```

Palavras-chave e identificadores não diferenciam maiúsculas. `--` inicia um comentário até o fim da linha.

### Semântica

- Lógica de três valores: comparar com `NULL` dá desconhecido, e `WHERE` só aceita verdadeiro. Em `ORDER BY`, `NULL` vem primeiro.
- `INT` e `FLOAT` se comparam pelo valor exato, inclusive além de 2⁵³. A única conversão implícita na escrita é `INT` → `FLOAT`.
- Em uma transação explícita, erros de sintaxe e semânticos não a afetam; qualquer outro erro a aborta, e a sessão exige `ROLLBACK`.

### Planejador

Escolhe um único caminho, por regras fixas e sem estatísticas: igualdade na chave primária, igualdade (ou `IS NULL`) em índice, intervalo na chave primária, intervalo em índice e, por fim, `SeqScan`. Só termos ligados por `AND` limitam a varredura. O `WHERE` completo é sempre reavaliado sobre cada linha, então o índice só reduz o que se lê, sem decidir o resultado. `Sort` some do plano quando a varredura já entrega a ordem pedida.
