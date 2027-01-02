<a id="overview"></a>
# StepPort Playground

**Primeira vez aqui?** [Inicie o serviço, crie um pagamento e observe uma nova tentativa](first-payment.md#overview)
em um projeto descartável com portas próprias. Os exemplos de referência
abaixo usam as portas padrão.

Teste um pagamento com um serviço Go e duas instâncias independentes do WireMock.
Use apenas dados sintéticos. Os pagamentos ficam na memória durante a execução
de cada servidor. Você também pode [registrar cada criação no PostgreSQL](postgresql.md#overview),
[verificar o ID de um pagamento e a expiração da chave no Redis](redis.md#overview) ou
[armazenar relatórios concluídos no cache do Redis](persistence.md#reports).
Execute as [verificações independentes](persistence.md#baseline) separadamente.
O serviço não depende do StepPort.

Execute o [perfil isolado do RabbitMQ](rabbitmq-run.md#overview) para
[eventos de autorização](rabbitmq.md#authorization) e
[comandos de estorno](rabbitmq.md#refund), incluindo
[reentrega e rejeição](rabbitmq.md#failure).
As [verificações HTTP atuais](rabbitmq.md#baseline) dispensam o broker.

Execute as [verificações isoladas do S3](s3-run.md#overview) para solicitar um
relatório via HTTP e ler o [objeto publicado](s3.md#object) de forma independente.
A simulação local dispensa conta AWS. O ambiente padrão não faz chamadas ao S3.
Veja como [verificar a revisão com S3](s3-run.md#compatibility) antes de fixá-la.

Experimente [eventos em tempo real, exportações, recibos binários e anexos](streams.md#overview).
Confira [validadores, negociação, paginação e relatórios](semantics.md#overview).
Veja como [verificar imagens versionadas e restaurar uma versão anterior](release.md).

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
`BRL`. Leituras e escritas de pagamentos exigem um token Bearer e um ID de correlação.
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

Para o cliente deste exemplo, altere o valor para `9999` para registrar
uma recusa (201, `DECLINED`).
Teste um valor zero para obter `400 {"code":"INVALID_AMOUNT"}`.
Nenhuma dependência recebe a requisição inválida.

```sh
curl -i "$base/payments" -H "$auth" -H "$trace" \
  -H 'Content-Type: application/json' \
  -d '{"customerId":"11111111-1111-4111-8111-111111111111","amount":0,"currency":"BRL"}'
```

<a id="lifecycle"></a>
## Gerencie pagamentos

Use as variáveis do terminal da [criação](#payment). Este exemplo altera
e depois exclui aquele pagamento.

```sh
curl -fsS "$base/payments?status=AUTHORIZED&status=DECLINED" -H "$auth" -H "$trace"
curl -fsS -X PATCH "$base/payments/$id" -H "$auth" -H "$trace" \
  -H 'Content-Type: application/json' -d '{"description":"Order 714"}'
curl -fsS -X POST "$base/payments/$id/refund" -H "$auth" -H "$trace"
curl -i -X DELETE "$base/payments/$id" -H "$auth" -H "$trace"
```

- `GET /payments` retorna um array ordenado por ID. Informe um UUID em
  `customerId` e repita `status` para aceitar qualquer uma das decisões
  listadas. Ambos os filtros são opcionais.
- `PATCH /payments/{id}` aceita um objeto JSON contendo apenas uma
  `description` com texto não vazio. Retorna o registro atualizado.
- `POST /payments/{id}/refund` muda `AUTHORIZED` para `REFUNDED` uma única vez.
  Pagamentos recusados não admitem estorno. O estorno é local ao serviço de teste.
- `DELETE /payments/{id}` retorna 204 com corpo vazio. Uma consulta posterior retorna 404.

Para criar um pagamento com idempotência, inclua um único header
`Idempotency-Key` com valor não vazio em `POST /payments`. A chave é compartilhada
entre clientes da mesma instância do servidor. Requisições simultâneas com os
mesmos dados compartilham uma tentativa. Repetir a requisição retorna o corpo
e o Location originais com status 201, mesmo após edição ou exclusão. A
repetição nunca restaura um registro excluído. Alterar os dados retorna 409.
Uma falha na consulta do cliente libera a chave. Após tentar chamar o banco,
o serviço guarda até os erros, pois um timeout pode ocultar uma cobrança
concluída. Reiniciar descarta as chaves e os pagamentos em memória.

<a id="transport"></a>
## Verifique o comportamento HTTP

As rotas de teste a seguir exigem os mesmos headers dos pagamentos e nunca
chamam dependências. `GET /test/cookies` devolve um único cookie `locale`
não vazio via Set-Cookie com `Secure`, `HttpOnly` e `SameSite=Lax`. Em HTTP local,
inspecione o header da resposta diretamente. Um navegador pode recusar o cookie.
`GET /test/redirect` retorna 302 para `/health`.
`POST /test/xml` devolve um documento `application/xml` de até 64 KiB.
Diretivas XML, inclusive DTDs, são rejeitadas.

<a id="receipt"></a>
## Meça a entrega do recibo

Os perfis de `GET /test/receipt/{profile}` abaixo retornam um recibo
sintético com status 200 e `Content-Type: text/plain; charset=utf-8`.
Use o token Bearer e o
`X-Correlation-ID` da [criação](#payment). A resposta devolve o ID de
correlação. Você pode testar essa rota sem criar um pagamento.

| Perfil | Corpo | Bytes | Content-Length | Entrega |
|---|---|---:|---|---|
| `fixed` | `PAID` | 4 | 4 | Uma gravação |
| `empty` | Vazio | 0 | 0 | Apenas headers |
| `utf8` | `café` | 5 | 5 | Termina com os bytes `c3 a9` |
| `slow-headers` | `PAID` | 4 | 4 | Aguarda 400 ms antes de enviar os headers |
| `slow-body` | `PAID` | 4 | 4 | Envia os headers e aguarda 400 ms antes do primeiro byte do corpo |
| `streamed` | `PAID` | 4 | Ausente | Envia `PA`, aguarda 400 ms e grava `ID` |

Os corpos não têm quebra de linha no final. Conte apenas os bytes do
conteúdo, excluindo a estrutura de transporte HTTP. O envio imediato de um
trecho não garante uma leitura separada no cliente. O servidor controla a
pausa e as medições do cliente também incluem escalonamento e transporte.
Um perfil desconhecido ou uma query string retorna 400 com `INVALID_REQUEST`.
O servidor interrompe a espera em caso de desconexão. A rota não mantém
estado nem chama os serviços de clientes, banco ou notificações.

```sh
curl --no-buffer -i "$base/test/receipt/streamed" -H "$auth" -H "$trace"
python3 -B scripts/smoke.py
```

O [teste de fumaça com Compose](../../scripts/smoke.py) verifica cada corpo
e tamanho declarado, observa pelo menos 200 ms de cada pausa em loopback e
confere os históricos dos três mocks antes de criar pagamentos. Ao terminar,
remove o próprio ambiente. [Fixe o SHA completo do commit testado](#isolation)
ao compartilhar os resultados.

<a id="interruptions"></a>
## Reproduza respostas interrompidas

Use a [rota autenticada de recibos](#receipt) diretamente via HTTP/1.1.
Estes cinco perfis exigem GET. HEAD retorna 405. Um GET com outra versão
do HTTP retorna 505 se chegar ao handler. Evite proxies que acumulem a
resposta em buffer ao testar leituras individuais.

| Perfil | O que o cliente observa |
|---|---|
| `disconnect` | O servidor fecha a conexão antes de enviar o status ou os headers. |
| `truncated` | A resposta 200 declara quatro bytes. Só `PA` chega antes do fechamento da conexão. A leitura do corpo completo falha. |
| `stall-headers` | Aguarda dois segundos antes de receber o status 200 e o corpo completo. |
| `stall-body` | Recebe o status 200 e os headers, depois aguarda dois segundos pelo primeiro byte do corpo. |
| `stall-prefix` | Recebe o status 200, os headers e `PA`, depois aguarda dois segundos por `ID`. |

Os perfis com pausa declaram quatro bytes e completam `PAID` se o cliente
mantiver a conexão. A desconexão cancela a espera. A pausa de dois segundos
também permite entregar um recibo pendente durante o prazo de cinco segundos
para o encerramento do servidor. Cada chamada é independente.

O primeiro comando deve imprimir `PA` e falhar por timeout. Execute o
segundo comando após esse erro para verificar a entrega do próximo
recibo. O [teste de fumaça com Compose](../../scripts/smoke.py) verifica
os cinco pontos de falha e a chamada bem-sucedida seguinte em um ambiente novo.

```sh
curl --http1.1 --no-buffer -i --max-time 1 "$base/test/receipt/stall-prefix" -H "$auth" -H "$trace"
curl --http1.1 -fsS "$base/test/receipt/fixed" -H "$auth" -H "$trace"
```

O [teste de cancelamento no banco](../../internal/payments/cancellation_test.go)
usa conexões reais de loopback e cancela o pagamento depois que o banco
lê a requisição de autorização. O teste verifica se o banco detecta
o cancelamento. Quem fez a chamada fica sem resposta ao pagamento.
Na mesma instância, a repetição com a chave e os dados originais retorna
502 com `INVALID_BANK_RESPONSE`. O banco pode já ter feito a cobrança.
O Playground conserva esse resultado sem tentar outra autorização, gravar
um pagamento ou notificar o cliente. Se o prazo do banco expirar, o serviço
retorna 504 com `BANK_TIMEOUT`.
[Reiniciar a instância](#isolation) apaga as chaves em memória.

<a id="contract"></a>
## Contrato HTTP

`POST /payments` aceita um único objeto JSON de até 64 KiB. Primeiro chama
`GET /customers/{customerId}`. O corpo da resposta 200 deve conter o mesmo
UUID em `id`. Em seguida, o serviço envia os três campos de entrada para
`POST /authorizations`. O corpo da resposta 200 deve conter `decision` com
valor `AUTHORIZED` ou `DECLINED`. As duas chamadas e a resposta de pagamento
levam `X-Correlation-ID`. O token Bearer fica no Playground.
Cada tentativa tem um limite de 500 ms. Para mudar o prazo do banco,
defina `BANK_TIMEOUT` com uma duração positiva do Go de até `3s`, deixando
tempo para as consultas de cliente e para a resposta HTTP. Os
redirecionamentos e as novas tentativas de cobrança estão desativados.
Só uma resposta 503 do serviço de clientes provoca uma segunda consulta
com o mesmo ID de correlação. Use o cliente `22222222-2222-4222-8222-222222222222`
para esgotar as duas tentativas.

| Status | Código de erro | Significado |
|---|---|---|
| 400 | `MISSING_CORRELATION_ID`, `INVALID_REQUEST`, `INVALID_AMOUNT` | Correlação ausente, entrada inválida ou valor não positivo |
| 401 | `UNAUTHORIZED` | Token ausente ou inválido. Inclui o desafio Bearer |
| 404 | `PAYMENT_NOT_FOUND` | ID de pagamento desconhecido |
| 409 | `IDEMPOTENCY_CONFLICT`, `NOT_AUTHORIZED`, `ALREADY_REFUNDED` | Chave reutilizada com dados diferentes ou estorno inválido |
| 415 | `UNSUPPORTED_MEDIA_TYPE` | A rota exige JSON, XML ou formulário multipart |
| 422 | `CUSTOMER_NOT_FOUND` | O serviço de clientes retornou 404. O banco não foi chamado |
| 502 | `INVALID_CUSTOMER_RESPONSE`, `INVALID_BANK_RESPONSE` | Dependência indisponível, status inesperado ou corpo inválido |
| 503 | `CUSTOMER_UNAVAILABLE` | O serviço de clientes retornou 503 duas vezes. O banco não foi chamado |
| 503 | `PAYMENT_STORAGE_UNAVAILABLE` | Gravação no [PostgreSQL](postgresql.md#failures) ou no [Redis](redis.md#failures) sem confirmação após a chamada ao banco |
| 504 | `CUSTOMER_TIMEOUT`, `BANK_TIMEOUT` | Prazo da dependência esgotado |

<a id="exhaustion"></a>
## Repita um pagamento após duas falhas na consulta do cliente

Execute `python3 -B scripts/smoke.py` na raiz do repositório. Antes da
[recuperação bem-sucedida](#recovery), o [teste de fumaça](../../scripts/smoke.py)
envia duas vezes o mesmo pagamento para o [cliente indisponível](../../wiremock/unavailable.json)
`22222222-2222-4222-8222-222222222222`. Os dois envios usam 1250 centavos
em BRL e a mesma chave de idempotência recém-gerada. Cada envio tem seu
próprio ID de correlação.

| Envio | Resposta do pagamento | Consultas GET do cliente com esse ID de correlação | Total de consultas GET até aqui |
|---|---|---|---:|
| Primeiro | 503 `CUSTOMER_UNAVAILABLE` | 503, 503 | 2 |
| Mesma chave e mesmos dados | 503 `CUSTOMER_UNAVAILABLE` | 503, 503 | 4 |

A primeira falha libera a chave. Duas novas consultas distinguem uma nova
tentativa de um erro em cache. O teste confere o histórico completo antes
de repetir o pagamento e verifica se o primeiro par de IDs de evento permanece
na mesma posição. Cada chamada deve corresponder ao caminho exato do cliente
com o ID de correlação esperado, sem `Authorization` nem `Idempotency-Key`.

Após cada falha e novamente dois segundos após a segunda, a lista de
pagamentos e os históricos de banco e notificações devem estar vazios.
O teste também rejeita consultas extras ou sem correspondência. Cada
execução remove seu próprio projeto Compose. Repita o teste para obter
históricos vazios e novas chaves. Ao compartilhar os resultados, registre
o [commit testado após o merge](#isolation).

<a id="recovery"></a>
## Reproduza a recuperação do serviço de clientes

Execute o [teste de fumaça](../../scripts/smoke.py) na raiz do repositório
para reproduzir o P10 com Docker Compose e Python, sem depender do StepPort.

```sh
python3 -B scripts/smoke.py
```

Para o cliente `33333333-3333-4333-8333-333333333333`, a primeira chamada
`GET /customers/{customerId}` retorna 503. A segunda retorna 200.
O [cenário do WireMock](../../wiremock/recovery.json) mantém o cliente
disponível nas consultas seguintes da mesma instância. O banco recebe um
único `POST /authorizations` de 1250 centavos em BRL. As duas consultas e a
chamada ao banco levam o ID de correlação original. Nenhuma dependência
pode receber `Authorization` ou `Idempotency-Key`.

O teste repete o pagamento com a mesma chave e um novo ID de correlação.
Espera um único pagamento armazenado, o corpo original da resposta 201,
históricos de cliente e banco inalterados e uma notificação desse pagamento
em uma janela de dois segundos. Verifica o histórico completo de cada mock
na ordem registrada por ele, inclusive os status configurados e registrados.
Uma requisição extra ou sem correspondência causa falha. O cliente ausente
`44444444-4444-4444-8444-444444444444` tem mapeamento 404 explícito para que
uma rota incorreta não passe por uma consulta válida.

Cada execução inicia um novo projeto Compose com notificações ativadas e
remove apenas esse projeto ao terminar. Repita o comando para obter um novo
503. Ao compartilhar os resultados, registre o SHA completo do commit após
o merge que passou no [build isolado](#isolation) para que os consumidores
possam fixar essa revisão.

<a id="smoke-status"></a>
## Diagnostique um status inesperado no teste de fumaça

O [teste de fumaça](../../scripts/smoke.py) identifica a operação que falhou
e mostra o método, o modelo da rota e os dois status HTTP. Neste exemplo,
o pagamento já estava estornado na primeira tentativa de estorno.

```text
Refund payment (POST /payments/{id}/refund) expected HTTP 200, got 409 (ALREADY_REFUNDED)
```

Confira qual pagamento o teste selecionou e se uma ação anterior já o
estornou. [Repita em um projeto novo](#recovery). Omita IDs reais, cursores,
headers e corpos das requisições e respostas nos relatórios. A mensagem inclui
apenas um código de erro reconhecido pelo serviço, quando disponível. Se o
corpo estiver ilegível, for inválido ou exceder 4 KiB, a diferença entre os
status ainda identifica a falha.

<a id="notifications"></a>
## Teste notificações assíncronas

O envio vem desativado. Pare o ambiente original com `docker compose down`
e adicione o [serviço de notificações](../../compose.notifications.yaml)
na porta 9093 de loopback (altere com `NOTIFICATION_PORT`).

```sh
docker compose -f compose.yaml -f compose.notifications.yaml up --build --wait
```

[Crie um pagamento](#payment), consulte o registro de chamadas e pare o ambiente.

```sh
curl -fsS http://127.0.0.1:9093/__admin/requests
docker compose -f compose.yaml -f compose.notifications.yaml down
```

Cada nova autorização dispara um `POST /notifications` em segundo plano
com `X-Correlation-ID` e um corpo JSON contendo apenas `paymentId`. O mock
retorna 204. Recusas, falhas de pagamento e repetições idempotentes nunca
disparam o envio. A resposta do pagamento não aguarda a entrega. Em caso
de falha ou timeout da notificação (500 ms), o pagamento permanece inalterado.
Não há novas tentativas de envio. Ao encerrar, o servidor cancela as notificações
pendentes e aguarda o término das tarefas.

<a id="external"></a>
## Execute o binário fora do Docker

Use Go 1.26 e dois serviços HTTP compatíveis. Para reutilizar os mocks
incluídos, pare o ambiente anterior com `docker compose down` e execute
`docker compose up --wait customer bank`. As configurações opcionais incluem
`LISTEN_ADDR`, `BANK_TIMEOUT` e `NOTIFICATION_URL` (URL base das notificações).
Para testar a gravação, escolha um perfil entre [PostgreSQL](postgresql.md#configuration),
[repetição de pagamentos no Redis](redis.md#configuration) e [relatórios no Redis](persistence.md#report-settings).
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
Os testes do serviço ficam aqui. Consulte os [cenários do framework](https://github.com/stepport/stepport-go/tree/main/acceptance/features)
no StepPort Go. Para testes independentes, use os [mocks incluídos](first-payment.md#recovery)
e ative as [notificações](#notifications) quando quiser verificar a entrega.
