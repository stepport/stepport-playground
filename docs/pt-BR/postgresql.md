<a id="overview"></a>
# Verifique a criação de pagamentos no PostgreSQL

Use o [ambiente com PostgreSQL](../../compose.postgresql.yaml) para confirmar
que a criação e a repetição de um pagamento geram um só registro e uma só
chamada ao banco. O [ambiente HTTP padrão](index.md#run) e o teste de
fumaça continuam funcionando sem banco de dados.

Para a verificação automática, use Python 3.12 e Docker Compose v2 na raiz do
repositório. O [teste de integração](../../scripts/postgresql.py) cria um
projeto descartável, verifica gravações bem-sucedidas e falhas e remove o
projeto ao terminar.

```sh
python3 -B scripts/postgresql.py
```

<a id="replay"></a>
## Confira uma repetição

Execute este bloco na raiz do repositório com curl. Ele usa o cliente de
exemplo em uma base nova, gera senhas hexadecimais distintas e uma chave nova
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
  bank="http://$(stack port bank 8080)"
  key=$(python3 -c 'import uuid; print(uuid.uuid4())')
  for trace in first replay
  do
    curl -ifsS --max-time 5 "$base/payments" \
      -H "Authorization: Bearer $PLAYGROUND_TOKEN" -H "X-Correlation-ID: $trace" \
      -H "Idempotency-Key: $key" -H 'Content-Type: application/json' \
      -d '{"customerId":"11111111-1111-4111-8111-111111111111","amount":1250,"currency":"BRL"}'
    stack exec -T postgres psql -X -v ON_ERROR_STOP=1 -U payment_reader -d payments <<'SQL'
SELECT id, customer_id, amount, currency, status
FROM playground.payment_creations
WHERE customer_id = '11111111-1111-4111-8111-111111111111';
SQL
  done
  curl -fsS --max-time 5 "$bank/__admin/requests/count" \
    -H 'Content-Type: application/json' -d '{"method":"POST","url":"/authorizations"}'
)
```

Espere duas respostas 201 com o mesmo ID de pagamento, corpo e `Location`.
Cada resposta devolve o ID de correlação da respectiva requisição. Cada
consulta deve mostrar uma linha com esse ID de pagamento, o cliente de
exemplo, `1250` centavos, `BRL` e `AUTHORIZED`. O histórico do banco deve
indicar `"count": 1`. Filtre apenas pelo cliente para que um segundo pagamento
com ID diferente também apareça.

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
