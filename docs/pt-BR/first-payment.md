<a id="overview"></a>
# Acompanhe um pagamento quando a consulta ao cliente falha

Crie dois pagamentos sintéticos. No segundo, observe como o Playground repete
a consulta ao serviço de clientes e solicita uma única autorização ao banco.
Você precisa do Docker Compose com `--wait`, curl e Python 3.12. Execute os
blocos em ordem, na raiz do repositório, em um mesmo shell POSIX com `awk` e
`tr`. [Remova o ambiente](#cleanup) antes de repetir o exercício, mesmo se
algum passo falhar.

<a id="health"></a>
## 1. Inicie um serviço sem dados anteriores

Use um projeto Compose exclusivo para esta execução e deixe o Docker
escolher portas livres na interface de loopback. A função `stack` aplica
essas configurações apenas a cada comando.

```sh
project="payments-$(python3 -c 'import uuid; print(uuid.uuid4().hex)')"
stack() {
  PLAYGROUND_PORT=0 CUSTOMER_PORT=0 BANK_PORT=0 PLAYGROUND_TOKEN=local-example \
    docker compose -p "$project" -f compose.yaml "$@"
}
stack up --build --wait --wait-timeout 90
base="http://$(stack port playground 8080)"
curl -fsSi --max-time 5 "$base/health"
```

Espere HTTP 200 e `{"status":"UP"}`. Essa chamada verifica o processo.
A próxima requisição usa os serviços de clientes e do banco.

<a id="payment"></a>
## 2. Crie e consulte um pagamento

Com o serviço em execução, envie 1.250 centavos (R$ 12,50) para o cliente
de exemplo. Use o `Location` retornado pelo POST para fazer o GET.

```sh
auth="Authorization: Bearer local-example"
trace="X-Correlation-ID: demo-01"
payment=$(curl -fsSi --max-time 5 "$base/payments" -H "$auth" -H "$trace" \
  -H 'Content-Type: application/json' \
  -d '{"customerId":"11111111-1111-4111-8111-111111111111","amount":1250,"currency":"BRL"}')
printf '%s\n' "$payment"
location=$(printf '%s\n' "$payment" | tr -d '\r' | awk 'tolower($1)=="location:" { print $2 }')
curl -fsSi --max-time 5 "$base$location" -H "$auth" -H "$trace"
```

Espere **201** e `Location: /payments/{id}` na criação, depois **200** com
o mesmo ID, valor e status `AUTHORIZED`. Cada novo pagamento recebe um ID
próprio.

<a id="recovery"></a>
## 3. Observe a nova tentativa

Mantenha o mesmo projeto e token. Envie um pagamento para o cliente do
cenário de recuperação com um novo ID de correlação. Execute este bloco
uma única vez por projeto novo.

```sh
curl -fsSi --max-time 5 "$base/payments" -H "$auth" -H 'X-Correlation-ID: demo-02' \
  -H 'Content-Type: application/json' \
  -d '{"customerId":"33333333-3333-4333-8333-333333333333","amount":1250,"currency":"BRL"}'
```

Quem enviou o pagamento recebe **201** e `AUTHORIZED`. Para observar a nova
tentativa, leia o histórico de cada WireMock em ordem cronológica e filtre
por esse ID de correlação.

```sh
for service in customer bank
do
  curl -fsS --max-time 5 "http://$(stack port "$service" 8080)/__admin/requests" |
    python3 -c '
import json, sys
for event in reversed(json.load(sys.stdin)["requests"]):
    request = event["request"]
    headers = {k.lower(): v for k, v in request["headers"].items()}
    if headers.get("x-correlation-id") == "demo-02":
        print(request["method"], request["url"], event["response"]["status"])'
done
```

```text
GET /customers/33333333-3333-4333-8333-333333333333 503
GET /customers/33333333-3333-4333-8333-333333333333 200
POST /authorizations 200
```

Ao receber 503, o Playground repete a consulta ao cliente uma única vez.
O banco recebe um pedido de autorização após o sucesso da consulta.

Os [mapeamentos incluídos](../../wiremock) definem as respostas. Após o
primeiro 503, o [cenário de recuperação](../../wiremock/recovery.json)
mantém o serviço disponível. Trocar apenas o ID de correlação não restaura
a falha inicial. Uma suíte externa pode configurar os próprios mocks e
inspecionar as requisições recebidas. Use instâncias separadas para evitar
que as respostas incluídas e o histórico de chamadas interfiram nas
verificações da suíte.

<a id="cleanup"></a>
## 4. Remova o ambiente e repita

No mesmo shell, remova apenas os contêineres, a rede e a imagem do serviço
construída localmente para este projeto.

```sh
stack down --rmi local
```

[Comece de novo](#health) com os históricos de pagamentos e dos mocks vazios.
Confira se a segunda execução também mostra 503 → 200 e uma autorização para
`demo-02`. O [teste de fumaça independente](../../scripts/smoke.py) também
verifica a [repetição idempotente e a entrega de notificações](index.md#recovery)
em um projeto descartável próprio.

<a id="next"></a>
## Escolha a próxima tarefa

- Ative o [serviço adicional de notificações](index.md#notifications) para
  observar a entrega em segundo plano. O ambiente padrão o mantém desativado.
- Experimente um perfil de armazenamento opcional por vez. O
  [PostgreSQL](postgresql.md#overview) registra as criações e o
  [Redis](redis.md#overview) registra as chaves de idempotência.
- Explore a [entrega de recibos](index.md#receipt), os [streams e arquivos](streams.md#overview),
  a [paginação](semantics.md#pages) ou a [consulta periódica de relatórios](semantics.md#reports).
  Siga as instruções de cada guia para usar as portas e variáveis de shell
  correspondentes.
