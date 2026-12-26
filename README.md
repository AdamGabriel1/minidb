# minidb

**[Experimente no navegador](https://adamgabriel1.github.io/minidb/)**: o banco roda inteiro na sua máquina, sem instalar nada.

Banco de dados embarcado em Go, transacional e persistente: B+Tree em páginas de 4 KB, WAL com recuperação após falha, MVCC com Snapshot Isolation e um subconjunto de SQL. Usa só a biblioteca padrão (Go 1.22+).

O projeto está descrito em [docs/ARQUITETURA.md](docs/ARQUITETURA.md).

## Uso

```sh
go build ./cmd/minidb
./minidb loja.db               # interativo; .help lista os comandos
./minidb loja.db < roteiro.sql # para no primeiro erro
```

### Ver o banco por dentro

```sh
./minidb studio loja.db    # abre em http://127.0.0.1:8095, só nesta máquina
```

A página tem duas sessões SQL e mostra, a cada comando, os nós da B+Tree, as versões de cada linha (e qual delas cada transação enxerga) e os registros do WAL. O arquivo fica travado enquanto o studio está aberto.

O mesmo studio roda sem servidor, com o banco na memória do navegador. Nessa versão dá também para "matar o processo" e ver a recuperação pelo WAL:

```sh
./scripts/montar-site.sh                 # gera dist/, com cerca de 5 MB
python3 -m http.server -d dist 8096      # http://localhost:8096
```

### Pela rede

```sh
./minidb serve loja.db      # atende em 127.0.0.1:5480 e segura o arquivo
./minidb connect            # em quantos terminais quiser; cada um é uma sessão
```

Outros programas podem usar o mesmo endereço: mande uma linha de JSON e leia uma linha de volta.

```sh
$ echo '{"sql": "SELECT id, nome FROM cliente"}' | nc -N 127.0.0.1 5480
{"resultados":[{"colunas":["id","nome"],"linhas":[[1,"Ana"]],"afetadas":0}],"transacao":false}
```

Fechar a conexão desfaz a transação aberta. O protocolo não tem senha nem criptografia, por isso só aceita endereço local; de outra máquina, use um túnel SSH (`ssh -L 5480:127.0.0.1:5480 servidor`). Um INT acima de 2^53 é enviado exato, mas algumas linguagens o arredondam ao ler JSON.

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
go test ./tests -run SQLite -sqlite.runs 6000 -timeout 20m  # compara com o sqlite3, com comandos aleatórios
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

## Licença

MIT. Veja [LICENSE](LICENSE).
