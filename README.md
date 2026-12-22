# minidb

Banco de dados embarcado em Go, transacional e persistente: B+Tree em páginas de 4 KB, WAL com recuperação após falha, MVCC com Snapshot Isolation e um subconjunto de SQL. Usa só a biblioteca padrão (Go 1.22+).

O projeto está descrito em [docs/ARQUITETURA.md](docs/ARQUITETURA.md).

## Uso

```sh
go build ./cmd/minidb
./minidb loja.db               # interativo; .help lista os comandos
./minidb loja.db < roteiro.sql # para no primeiro erro
```

```sql
CREATE TABLE cliente (id INT PRIMARY KEY, nome TEXT, saldo FLOAT, ativo BOOL);
CREATE INDEX cliente_nome ON cliente (nome);
INSERT INTO cliente VALUES (1, 'Ana', 10.5, TRUE), (2, 'Bia', NULL, FALSE);
EXPLAIN SELECT id FROM cliente WHERE nome = 'Ana';
```

Em Go, de dentro deste módulo:

```go
db, err := engine.Open("loja.db", engine.Options{})
if err != nil { ... }
defer db.Close()

s := db.Session()
defer s.Close()
_, err = s.Exec("BEGIN; UPDATE cliente SET saldo = 5 WHERE id = 1; COMMIT")
if errors.Is(err, mvcc.ErrWriteConflict) { /* s.Exec("ROLLBACK") e repita */ }
```

## Testes

```sh
go test ./...                    # completo
go test -race ./...              # com detector de corridas; leva alguns minutos
go test -race -short ./...       # versão rápida
go test ./tests -fuzz FuzzBTree  # também FuzzParse e FuzzWAL
```

## Limites conhecidos

- Toda tabela precisa de uma `PRIMARY KEY` de uma coluna.
- Não há `DROP`, `ALTER`, `JOIN`, agregação nem aritmética. `SET` aceita valores, colunas e condições.
- Um valor indexado (ou chave primária) comporta até cerca de 750 bytes; em um índice, a soma dele com a chave primária. Outros valores, até 16 MB por linha.
- O resultado de uma consulta é montado inteiro em memória.
- Commits são serializados, um `fsync` por commit.
- O `Vacuum` é manual (`.vacuum` ou `DB.Vacuum()`). As páginas liberadas são reutilizadas, mas o arquivo não encolhe.
- Snapshot Isolation permite *write skew*.
