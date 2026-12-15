<a id="overview"></a>
# Verifique a repetição de um pagamento no Redis

Um segundo `POST /payments` com a mesma chave e os mesmos dados deve retornar
o pagamento original e manter o instante de expiração da chave no Redis.
As duas requisições juntas devem gerar uma só chamada ao banco.
O [ambiente padrão](index.md#run) dispensa o Redis.

Na raiz do repositório, use Python 3.12 e Docker Compose v2 para executar o
[teste de integração](../../scripts/redis_replay.py). Ele verifica as respostas
HTTP, os dados no Redis, as chamadas aos serviços de clientes e do banco,
as restrições de acesso, as colisões e a repetição após a expiração.
Ao terminar, remove o projeto descartável.

```sh
python3 -B scripts/redis_replay.py
```

<a id="replay"></a>
## Confira uma repetição

Execute este exemplo com curl no mesmo diretório. Ele inicia um novo
[ambiente com Redis](../../compose.redis.yaml) com portas HTTP dinâmicas.
Ao sair, o `trap` remove apenas os recursos deste projeto, mesmo se a
preparação falhar.

```sh
(
  set -eu
  new_id() {
    python3 -c 'import uuid; print(uuid.uuid4())'
  }
  random_password() {
    python3 -c 'import secrets; print(secrets.token_hex(24))'
  }
  PLAYGROUND_REDIS_RUN_ID=$(new_id)
  PLAYGROUND_REDIS_WRITER_PASSWORD=$(random_password)
  PLAYGROUND_REDIS_READER_PASSWORD=$(random_password)
  PLAYGROUND_REDIS_FIXTURE_PASSWORD=$(random_password)
  export PLAYGROUND_REDIS_RUN_ID PLAYGROUND_REDIS_WRITER_PASSWORD
  export PLAYGROUND_REDIS_READER_PASSWORD PLAYGROUND_REDIS_FIXTURE_PASSWORD
  export PLAYGROUND_PORT=0 CUSTOMER_PORT=0 BANK_PORT=0 PLAYGROUND_TOKEN=local-example
  stack() {
    docker compose -p "payments-$PLAYGROUND_REDIS_RUN_ID" -f compose.yaml -f compose.redis.yaml "$@"
  }
  trap 'stack down --volumes --rmi local' EXIT
  stack up --build --wait --wait-timeout 90
  base="http://$(stack port playground 8080)"
  bank="http://$(stack port bank 8080)"
  key=$(new_id)
  digest=$(printf %s "$key" | python3 -c '
import hashlib, sys
print(hashlib.sha256(sys.stdin.buffer.read()).hexdigest())')
  entry="playground:$PLAYGROUND_REDIS_RUN_ID:idempotency:$digest"
  for trace in first replay
  do
    curl -ifsS --max-time 5 "$base/payments" \
      -H "Authorization: Bearer $PLAYGROUND_TOKEN" -H "X-Correlation-ID: $trace" \
      -H "Idempotency-Key: $key" -H 'Content-Type: application/json' \
      -d '{"customerId":"11111111-1111-4111-8111-111111111111","amount":1250,"currency":"BRL"}'
    stack exec -T redis sh -c '
      export REDISCLI_AUTH="$PLAYGROUND_REDIS_READER_PASSWORD"
      exec redis-cli -e --raw --user payment_reader' <<EOF
MULTI
GET $entry
PEXPIRETIME $entry
TIME
EXEC
EOF
  done
  curl -fsS --max-time 5 "$bank/__admin/requests/count" \
    -H 'Content-Type: application/json' -d '{"method":"POST","url":"/authorizations"}'
)
```

Espere duas respostas 201 com o mesmo corpo e o mesmo `Location`. Cada uma
devolve o ID de correlação da respectiva requisição. Após `OK` e três linhas
com `QUEUED`, cada leitura do Redis mostra o ID do pagamento, o instante de
expiração em milissegundos Unix e a hora do servidor em segundos e
microssegundos. Os dois primeiros valores devem permanecer idênticos.
Verificar só o tempo restante pode deixar uma renovação passar despercebida.
O histórico do banco deve indicar `"count": 1`.

<a id="configuration"></a>
## Configure o Redis

Use dados sintéticos e um servidor primário descartável por execução em
uma rede privada. A conexão não usa TLS. O Compose mantém o Redis sem porta
publicada no host. A [imagem](../../redis/Dockerfile) fixa o Redis 7.4.12
Alpine pelo digest. O [script de inicialização](../../redis/start.sh)
grava as regras de acesso em `tmpfs` e desativa a persistência.
Mantenha as senhas e a configuração expandida do Compose fora dos logs.

Para [executar o binário fora do Docker](index.md#external), configure as três
variáveis juntas. Deixe-as vazias para desativar o Redis. O serviço não
inicia se a configuração estiver incompleta ou se `PLAYGROUND_POSTGRES_URL`
também tiver um valor.

| Variável | Valor |
|---|---|
| `PLAYGROUND_REDIS_ADDR` | Host e porta do primário, por exemplo `redis:6379` no Compose |
| `PLAYGROUND_REDIS_RUN_ID` | Novo UUID em minúsculas compartilhado pelo serviço e pelo teste |
| `PLAYGROUND_REDIS_WRITER_PASSWORD` | Senha de `payment_writer`, que só pode executar `SET` nas chaves desta execução |

O contêiner do Redis também exige `PLAYGROUND_REDIS_READER_PASSWORD` para
`payment_reader` e `PLAYGROUND_REDIS_FIXTURE_PASSWORD` para a conta de teste
`fixture`. Gere três senhas aleatórias distintas com 32 a 64 caracteres
hexadecimais em minúsculas. O leitor pode usar `GET` e `PEXPIRETIME` nas
chaves desta execução, além de `TIME`, `MULTI` e `EXEC`. Mantenha as duas
senhas adicionais fora do serviço.

<a id="lifecycle"></a>
## Acompanhe a validade da chave

Com uma nova `Idempotency-Key` e uma decisão `AUTHORIZED` ou `DECLINED`,
o serviço tem 500 ms para conectar, autenticar e confirmar um único
`SET <key> <paymentId> NX PX 60000`. Só então pode disponibilizar o
pagamento, enviar a notificação aplicável e retornar 201. Requisições sem
a chave dispensam o Redis.

O [contrato de repetição](https://github.com/stepport/stepport-go/blob/8b64802fd7178b518412b362b1607453317a6092/docs/pt-BR/redis.md#record)
usa `playground:<runId>:idempotency:<digest>`. O digest é o SHA-256 dos bytes
exatos do valor do cabeçalho recebido pelo serviço, em hexadecimal minúsculo.
O valor armazenado é o UUID do pagamento original. Leituras, repetições,
conflitos, edições, estornos e exclusões preservam o valor e a expiração
definida para 60 segundos após a gravação.

A [reserva em memória](index.md#lifecycle) continua válida mesmo se a chave
expirar ou desaparecer. Na mesma instância, a repetição retorna o resultado
original sem recriar a chave nem chamar o banco. Reiniciar o serviço ou
mudar de instância pode permitir outra cobrança.

<a id="failures"></a>
## Trate uma gravação sem confirmação

Após a chamada ao banco, uma gravação que falha ou fica sem confirmação
resulta em 503 `PAYMENT_STORAGE_UNAVAILABLE` sem `Location`, pagamento em
memória ou notificação. Uma colisão preserva o registro existente. Se a
confirmação se perder, pode haver zero ou um registro. A instância guarda
a falha mesmo que o cliente se desconecte. A repetição não refaz a cobrança
nem a gravação. Considere o teste falho e remova apenas o projeto isolado.
Nunca limpe toda uma base compartilhada.
