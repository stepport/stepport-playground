<a id="overview"></a>
# Verifique a criação de pagamentos no PostgreSQL

Use o [ambiente com PostgreSQL](../../compose.postgresql.yaml) para confirmar
que uma autorização e uma recusa para o mesmo cliente geram dois registros
e duas chamadas ao banco, mesmo após uma repetição e um conflito de chave.
O [ambiente HTTP padrão](index.md#run) e o teste de
fumaça continuam funcionando sem banco de dados.

Para a verificação automática, use Python 3.12 e Docker Compose v2 na raiz do
repositório. O [teste de integração](../../scripts/postgresql.py) cria um
projeto descartável com um novo cliente, verifica gravações bem-sucedidas e
falhas e remove o projeto ao terminar. Execute duas vezes para conferir o isolamento.

```sh
python3 -B scripts/postgresql.py
python3 -B scripts/postgresql.py
```

<a id="replay"></a>
## Confira as duas decisões e repita a autorização

Execute este bloco na raiz do repositório com curl. Ele usa o cliente de
exemplo em uma base nova, gera senhas hexadecimais distintas e duas chaves novas
e atribui portas dinâmicas de loopback. Ao sair, o `trap` remove apenas os
contêineres, a rede, os volumes e a imagem local deste projeto, mesmo se a
preparação falhar.

```sh
(
  set -eu
  project="payments-$(python3 -c 'import uuid; print(uuid.uuid4().hex)')"
  random_password() {
    python3 -c 'import secrets; print(secrets.token_hex(24))'
  }
  PLAYGROUND_DB_PASSWORD=$(random_password)
  PLAYGROUND_WRITER_PASSWORD=$(random_password)
  PLAYGROUND_READER_PASSWORD=$(random_password)
  export PLAYGROUND_DB_PASSWORD PLAYGROUND_WRITER_PASSWORD PLAYGROUND_READER_PASSWORD
  export PLAYGROUND_PORT=0 CUSTOMER_PORT=0 BANK_PORT=0 PLAYGROUND_TOKEN=local-example
  stack() {
    docker compose -p "$project" -f compose.yaml -f compose.postgresql.yaml "$@"
  }
  trap 'stack down --volumes --rmi local' EXIT
  stack up --build --wait --wait-timeout 90
  base="http://$(stack port playground 8080)"
  key_a=$(python3 -c 'import uuid; print(uuid.uuid4())')
  key_b=$(python3 -c 'import uuid; print(uuid.uuid4())')
  inspect() {
    stack exec -T postgres psql -X -v ON_ERROR_STOP=1 -U payment_reader -d payments <<'SQL'
SELECT id, customer_id, amount, currency, status
FROM playground.payment_creations
WHERE customer_id = '11111111-1111-4111-8111-111111111111'
ORDER BY amount, id;
SQL
    for service in customer bank
    do
      curl -fsS --max-time 5 "http://$(stack port "$service" 8080)/__admin/requests" |
        python3 -c '
import json, sys
events = json.load(sys.stdin)["requests"]
print(sys.argv[1], len(events))
for event in reversed(events):
    req = event["request"]
    headers = {k.lower(): v for k, v in req["headers"].items()}
    print(req["method"], req["url"], headers.get("x-correlation-id"), req.get("body", ""))' "$service"
    done
  }
  submit() {
    body=$(printf '{"customerId":"11111111-1111-4111-8111-111111111111","amount":%s,"currency":"BRL"}' "$3")
    curl -isS --max-time 5 "$base/payments" \
      -H "Authorization: Bearer $PLAYGROUND_TOKEN" -H "X-Correlation-ID: $1" \
      -H "Idempotency-Key: $2" -H 'Content-Type: application/json' -d "$body"
    inspect
  }
  inspect
  submit invalid "$key_a" 0
  submit authorize "$key_a" 1250
  submit decline "$key_b" 9999
  submit replay "$key_a" 1250
  submit conflict "$key_a" 9999
)
```

Compare cada resultado com a [sequência esperada](persistence.md#decisions).
Após o 400 inicial, a consulta e os dois históricos continuam vazios. Anote
os dois IDs distintos das respostas 201. A leitura deve mostrar `1250`
centavos com `AUTHORIZED` e depois `9999` com `DECLINED`, ambos em BRL.
Confira todas as linhas do cliente para que uma duplicata com um novo ID
continue visível.

A repetição devolve o corpo e o `Location` da primeira resposta 201. O
conflito retorna 409. Cada resposta devolve o ID de correlação da respectiva
requisição. As duas linhas e as duas chamadas em cada histórico devem
permanecer inalteradas após as duas requisições.

<a id="configuration"></a>
## Configure a gravação

O Compose cria uma [imagem local de teste](../../postgres/Dockerfile) a partir
de uma versão fixa do PostgreSQL. O [script de inicialização](../../postgres/init.sql)
concede a `payment_writer` permissão de inserção e a `payment_reader` permissão
de leitura na tabela de criações. O Compose mantém o PostgreSQL sem portas
publicadas no host. O
exemplo executa o `psql` pelo socket local dentro do contêiner. O PostgreSQL
usa um sistema de arquivos temporário. Parar o contêiner descarta todas as
linhas. Use apenas dados sintéticos e uma base separada por suíte. Mantenha
credenciais e a configuração expandida do Compose fora dos logs.

Para [executar o binário fora do Docker](index.md#external), prepare uma base
inicializada e acessível e defina `PLAYGROUND_POSTGRES_URL` com uma URL
`postgres://` ou `postgresql://` com o usuário de gravação, o host e o nome da
base. Omita a variável ou deixe-a vazia para usar só memória. Ao iniciar, o
serviço valida a URL. A conexão ocorre ao receber uma decisão do banco. A rota
de saúde verifica apenas o processo.

O serviço tem 500 ms para conectar e executar uma única inserção com commit
automático. Só após a confirmação ele disponibiliza o pagamento em memória,
dispara a notificação aplicável e retorna 201. A decisão gravada permanece
`AUTHORIZED` ou `DECLINED` mesmo após edições, estornos e exclusões. Reiniciar
o serviço descarta os pagamentos e as chaves em memória. O serviço nunca os
recarrega a partir dos registros de criação.

<a id="failures"></a>
## Trate uma gravação sem confirmação

Se a gravação falhar após a chamada ao banco, espere 503
`PAYMENT_STORAGE_UNAVAILABLE` sem `Location`, pagamento em memória ou
notificação. Um rollback confirmado deixa zero registros. Se a confirmação
do commit se perder, pode haver zero ou um registro. Considere o teste falho
e inspecione a base isolada antes de remover o ambiente.

Requisições simultâneas com a mesma chave e os mesmos dados compartilham
uma tentativa. A instância em execução guarda o resultado após chamar o
banco, mesmo se a gravação falhar ou o cliente se desconectar. A repetição
não refaz a cobrança nem a inserção. Tentar de novo sem a chave original,
após reiniciar o serviço ou em outra instância pode gerar nova cobrança.
Veja [conflitos de chave e falhas na consulta do cliente](index.md#lifecycle).
