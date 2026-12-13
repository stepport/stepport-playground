<a id="overview"></a>
# StepPort Playground

Teste um pagamento com um serviço Go e duas instâncias independentes do WireMock.
Use apenas dados sintéticos. Os pagamentos ficam na memória durante a execução
de cada servidor. O serviço não depende do StepPort.

<a id="run"></a>
## Execute localmente

Na raiz do repositório, use Docker Compose v2 com `--wait`, curl e Python 3.
A imagem é construída localmente e dispensa publicação prévia em um registro.

```sh
docker compose up --build --wait --wait-timeout 90
curl -fsS http://127.0.0.1:9090/health
```

`GET /health` verifica o processo e retorna `200 {"status":"UP"}` sem
autenticação. O Compose publica as portas apenas na interface de loopback.
O serviço, o cliente e o banco usam as portas 9090, 9091 e 9092.
Altere-as com `PLAYGROUND_PORT`, `CUSTOMER_PORT` e `BANK_PORT`.
Os exemplos usam os valores padrão.

<a id="payment"></a>
## Crie e consulte um pagamento

Envie um inteiro positivo de 64 bits em centavos. A única moeda aceita é
`BRL`. As duas rotas de pagamento exigem um token Bearer e um ID de correlação.
Use o cliente de exemplo abaixo com os [mapeamentos incluídos](../../wiremock).

```sh
base=http://127.0.0.1:9090
auth="Authorization: Bearer ${PLAYGROUND_TOKEN:-local-example}"
trace="X-Correlation-ID: demo-01"
request='{"customerId":"11111111-1111-4111-8111-111111111111","amount":1250,"currency":"BRL"}'
payment=$(curl -fsS "$base/payments" -H "$auth" -H "$trace" \
  -H 'Content-Type: application/json' -d "$request")
printf '%s\n' "$payment"
id=$(printf '%s' "$payment" | python3 -c 'import json,sys; print(json.load(sys.stdin)["id"])')
curl -fsS "$base/payments/$id" -H "$auth" -H "$trace"
```

A criação retorna 201 e um header Location. A consulta retorna 200 com o
mesmo registro. O serviço gera um UUID de pagamento diferente a cada criação.

```json
{
  "id": "a5b9c6f0-1dd6-4eb7-98a2-535d6680301d",
  "customerId": "11111111-1111-4111-8111-111111111111",
  "amount": 1250,
  "currency": "BRL",
  "status": "AUTHORIZED"
}
```

Altere o valor para `9999` para registrar uma recusa (201, `DECLINED`).
Teste um valor zero para obter `400 {"code":"INVALID_AMOUNT"}`.
Nenhuma dependência recebe a requisição inválida.

```sh
curl -i "$base/payments" -H "$auth" -H "$trace" \
  -H 'Content-Type: application/json' \
  -d '{"customerId":"11111111-1111-4111-8111-111111111111","amount":0,"currency":"BRL"}'
```

<a id="contract"></a>
## Contrato HTTP

`POST /payments` aceita um único objeto JSON de até 64 KiB. Primeiro chama
`GET /customers/{customerId}`. O corpo da resposta 200 deve conter o mesmo
UUID em `id`. Em seguida, o serviço envia os três campos de entrada para
`POST /authorizations`. O corpo da resposta 200 deve conter `decision` com
valor `AUTHORIZED` ou `DECLINED`. As duas chamadas e a resposta de pagamento
levam `X-Correlation-ID`. O token Bearer fica no Playground.
Cada dependência tem um limite de 500 ms. Os redirecionamentos e as novas
tentativas de cobrança estão desativados.

| Status | Código de erro | Significado |
|---|---|---|
| 400 | `MISSING_CORRELATION_ID`, `INVALID_REQUEST`, `INVALID_AMOUNT` | Correlação ausente, entrada inválida ou valor não positivo |
| 401 | `UNAUTHORIZED` | Token ausente ou inválido. Inclui o desafio Bearer |
| 404 | `PAYMENT_NOT_FOUND` | ID desconhecido em `GET /payments/{id}` |
| 415 | `UNSUPPORTED_MEDIA_TYPE` | Envie `application/json` |
| 422 | `CUSTOMER_NOT_FOUND` | O serviço de clientes retornou 404. O banco não foi chamado |
| 502 | `INVALID_CUSTOMER_RESPONSE`, `INVALID_BANK_RESPONSE` | Dependência indisponível, status inesperado ou corpo inválido |
| 504 | `CUSTOMER_TIMEOUT`, `BANK_TIMEOUT` | Prazo da dependência esgotado |

<a id="external"></a>
## Execute o binário fora do Docker

Use Go 1.26 e dois serviços HTTP compatíveis. Para reutilizar os mocks
incluídos, pare o ambiente anterior com `docker compose down` e execute
`docker compose up --wait customer bank`. Apenas `LISTEN_ADDR` é opcional.
Mantenha o serviço em uma rede de testes confiável.

```sh
export CUSTOMER_URL=http://127.0.0.1:9091
export BANK_URL=http://127.0.0.1:9092
export PLAYGROUND_TOKEN=local-example
export LISTEN_ADDR=127.0.0.1:9090
go run ./cmd/playground
```

<a id="isolation"></a>
## Isole os testes e fixe uma revisão

Cada handler começa com armazenamento próprio e vazio. Inicie um processo
ou projeto Compose separado por suíte. Encerre apenas seu ambiente com
`docker compose down`. Isso descarta os pagamentos e o histórico dos mocks.
Execute `python3 scripts/smoke.py` para compilar e testar em ambiente isolado
com portas dinâmicas, contagem independente de chamadas e limpeza automática.

Para reproduzir o build a partir de um clone, defina `PLAYGROUND_REV` com o
SHA completo do commit escolhido pelo consumidor. Use um caminho livre para a worktree.

```sh
git worktree add --detach ../playground-pinned "${PLAYGROUND_REV:?Set a full commit SHA}"
(cd ../playground-pinned && python3 scripts/smoke.py)
git worktree remove ../playground-pinned
```

Consulte as [verificações de contribuição](../../CONTRIBUTING.md).
Os testes do serviço ficam aqui. Os [cenários do framework](https://github.com/stepport/stepport-go/tree/main/acceptance/features)
ficam no StepPort Go. O escopo inicial cobre P01–P07 e P16.
