<a id="overview"></a>
# Teste eventos de pagamento e estornos com RabbitMQ

O [perfil isolado AMQP 0-9-1](rabbitmq-run.md#overview) publica um evento
quando o serviço registra uma nova autorização. Repetir a chave de
idempotência preserva o resultado HTTP sem publicar novamente.
Os [exemplos versionados](../../contracts/rabbitmq-examples.json) abrangem
autorizações, [comandos de estorno](#refund), [rejeições e reentrega](#failure).
Os estornos via HTTP também funcionam com o perfil de mensageria desativado.

<a id="baseline"></a>
## Verifique o comportamento HTTP e revise os exemplos offline

Na raiz do repositório, use Go 1.26, Python 3.12 e Docker Compose v2
com `--wait`. O teste de fumaça faz o build local e remove o próprio projeto.

```sh
go test -count=1 ./internal/payments
python3 -B scripts/smoke.py
python3 -B -m unittest discover -s scripts -p 'test_rabbitmq_examples.py'
```

Os [testes de idempotência](../../internal/payments/idempotency_test.go)
verificam que requisições idênticas com a mesma chave compartilham uma
única criação por instância. O [teste de fumaça](../../scripts/smoke.py)
confere que a repetição preserva os históricos de chamadas ao cliente e ao
banco. Para um pagamento autorizado, o primeiro `POST /payments/{id}/refund`
retorna 200 e `REFUNDED`. O segundo retorna 409 `ALREADY_REFUNDED`.
Experimente o [ciclo de vida via HTTP](index.md#lifecycle) manualmente.

Os [testes offline](../../scripts/test_rabbitmq_examples.py) verificam uma
representação normalizada em JSON das mensagens. `creation` traz
apenas os campos HTTP relevantes em `requestHeaders`, `requestBody` e
`responseBody`. Não envie esse objeto como corpo do POST. Use a
[requisição completa de pagamento](index.md#payment).
No AMQP, mapeie `properties` para as propriedades nativas do cliente e
`headers` para valores tipados. Codifique apenas `body` como JSON.
O exemplo `rejected` preserva campos selecionados do histórico `x-death`
do broker. Substitua os IDs dos exemplos pelos desta execução.

<a id="profile"></a>
## Prepare uma execução isolada

Mantenha os perfis padrão, de notificações e de persistência sem broker.
Execute as [verificações independentes](../../scripts/rabbitmq.py) com
Docker na raiz do repositório. O script cria virtual hosts separados
com exchanges do tipo `direct` e verifica o roteamento com um cliente
AMQP comum.

```sh
python3 -B scripts/rabbitmq.py
```

O arquivo complementar do Compose define `PLAYGROUND_RABBITMQ_URL`
com o esquema `amqp`, host, porta, usuário `app`, senha de 64 caracteres
hexadecimais minúsculos e virtual host com prefixo `run-` seguido de
32 caracteres hexadecimais minúsculos.
Deixe a variável sem valor para desativar a publicação. O serviço rejeita
configurações inválidas e combinações com Redis ou PostgreSQL na
inicialização. Restrinja o transporte sem criptografia à rede local
isolada e mantenha a URL fora dos logs.

| Exchange | Chave de roteamento | Destino |
|---|---|---|
| `payment.events` | `payment.authorized.v1` | Assinante independente em `payment.reference` e uma fila separada para o observador |
| `payment.commands` | `payment.refund.v1` | Fila do serviço `payment.refunds` |
| `payment.commands` | `stock.reserve.v1` | Verificação independente de roteamento em `payment.command.reference` |
| `payment.dead` | `payment.refund.rejected.v1` | Fila de mensagens rejeitadas `payment.refunds.dead` |

Quem provisiona a topologia configura também o envio das mensagens
rejeitadas de `payment.refunds` para `payment.dead` com a chave de rejeição.
Use credenciais temporárias distintas por função, limitadas à execução.
O serviço publica eventos. O [consumidor](../../internal/payments/refund_worker.go)
tem acesso exclusivo para consumir a fila de estornos. O publicador de
teste só pode enviar comandos. Os observadores leem suas próprias filas
exclusivas com nomes gerados pelo servidor. Nunca vincule um observador
à exchange de comandos nem dispute as entregas da aplicação.

Confira os vínculos e aguarde o registro dos consumidores antes de enviar
qualquer requisição. A verificação de saúde HTTP por si só não garante
a prontidão do assinante. A cada teste, inicie uma nova observação no
registro e conte todas as entregas em **[0, 2000 ms)** por um relógio
monotônico, inclusive as anteriores à resposta HTTP. Conclua as ações nesse
intervalo. A falta de confirmação do registro, o estouro do prazo, a perda
de conexão do observador ou o esgotamento do buffer invalidam a verificação.
Aguarde todo o intervalo para comprovar uma contagem, inclusive zero.

<a id="authorization"></a>
## Verifique um evento de autorização

Use o [cliente de exemplo](index.md#payment) e uma nova `Idempotency-Key`
por caso. Confira separadamente os dois históricos do WireMock e as
entregas a cada assinante. Cada linha apresenta os totais de uma execução
isolada.

| `POST /payments` em centavos de BRL | HTTP | Chamadas ao cliente / banco | Eventos de autorização por assinante |
|---|---|---|---|
| 1250 | 201 `AUTHORIZED` | 1 / 1 | 1 |
| 9999 | 201 `DECLINED` | 1 / 1 | 0 |
| 0 | 400 `INVALID_AMOUNT` | 0 / 0 | 0 |
| 1250 duas vezes, mesma chave e correlações diferentes | Duas respostas 201 com corpo e `Location` idênticos | 1 / 1 | 1 |
| 1250 e depois 9999 com a mesma chave | 201 e depois 409 `IDEMPOTENCY_CONFLICT` | 1 / 1 | 1 |
| Duas requisições simultâneas de 1250 com a mesma chave | Duas respostas 201 para o mesmo ID | 1 / 1 | 1 |

Compare a exchange e a chave de roteamento observadas com o exemplo
`authorization`. Confira um `messageId` novo, `contentType` igual a
`application/json`, `type` igual à chave de roteamento original e o header
de aplicação `schemaVersion` com o inteiro 1 (`int32`). No JSON, compare
`paymentId` com o `id` retornado, `amount` e `currency` com a requisição e
`status` com `AUTHORIZED`. Omita tokens, chaves de idempotência originais
e dados do cliente.

Cada resposta HTTP ecoa seu próprio `X-Correlation-ID`. O `correlationId`
do evento deve vir da requisição que chegou ao banco, como `auth-01`.
Em requisições simultâneas, identifique essa requisição no histórico do
banco. Conte antes de comparar os campos para detectar duplicatas mesmo
quando o ID da mensagem ou da correlação mudar.

<a id="outcomes"></a>
## Interprete o resultado de uma publicação

Assim que chama o banco, o serviço passa a guardar o resultado daquela
chave, inclusive erros. Depois de registrar uma autorização, ele faz uma
tentativa síncrona de publicação com a opção `mandatory` antes de
responder. O [publicador](../../internal/payments/rabbitmq.go) usa uma
conexão e um canal exclusivos por tentativa. O prazo total de 500 ms
inclui preparação, publicação, confirmação e encerramento, mesmo se
o cliente HTTP se desconectar. Não há nova tentativa nem publicador em
segundo plano. Uma falha preserva o pagamento registrado e a resposta 201.

Relacione o ID da resposta ao registro do serviço
`rabbitmq authorization payment_id=<id> outcome=<outcome>`.
O registro omite o ID de correlação, as credenciais, a chave de
idempotência e o corpo.

| Resultado | Evidência |
|---|---|
| `confirmed` | O broker confirmou a publicação sem devolução. Verifique o assinante separadamente. |
| `unroutable` | O broker devolveu a mensagem, mesmo que também tenha confirmado a publicação. |
| `rejected` | O broker enviou uma confirmação negativa. |
| `unknown` | A escrita ou a confirmação teve resultado incerto. Uma cópia pode já existir. |
| `failed` | A preparação ou a conexão falhou antes do envio, inclusive se o ID de correlação exceder 255 bytes. |

O teste de fumaça inicia um ambiente novo sem nenhum vínculo
correspondente. Ele espera uma [devolução com a opção `mandatory`](https://www.rabbitmq.com/docs/confirms)
e nenhuma cópia roteada. Vincular um observador a essa rota invalidaria a
verificação. Repita a chave e confira os totais de uma consulta ao cliente,
uma chamada ao banco e uma tentativa de publicação. Reiniciar a instância
descarta o estado em memória.

<a id="refund"></a>
## Verifique um comando de estorno

1. Inicie uma [pilha temporária](rabbitmq-run.md#manual) com
   `PLAYGROUND_RABBITMQ_URL` e `PLAYGROUND_RABBITMQ_TEST_TOKEN`. Sem o token,
   a URL habilita apenas a publicação de autorizações. Com o token, aguarde
   o retorno 200 de `GET /health` após o registro do consumidor.
2. Crie um pagamento autorizado. Use o ID no exemplo `refund`. Envie uma
   vez como `command` com `messageId` novo, uma correlação como `refund-01`
   em `correlationId`, tipo `payment.refund.v1`, tipo de conteúdo
   `application/json` e `schemaVersion` igual a 1 em int32. Use UUIDs
   minúsculos com hífens para ambos os IDs. A correlação deve estar em
   UTF-8, ter conteúdo além de espaços, sem caracteres de controle e no
   máximo 255 bytes. O corpo deve conter exatamente um campo `paymentId`
   e caber em 64 KiB. Registre o resultado da publicação com `mandatory`
   e da confirmação. Nunca reenvie por timeout.
3. Em até dois segundos, confira em `GET /payments/{id}` o status 200,
   o ID original e `REFUNDED`. Confira um efeito no [registro de tentativas](#evidence)
   e compare os históricos completos dos dois mocks para confirmar que não
   houve chamadas adicionais. Repita apenas leituras. Um estorno posterior
   via HTTP deve retornar 409 `ALREADY_REFUNDED`.

O [consumidor](../../internal/payments/refund_worker.go) é exclusivo e usa
fila clássica, confirmações manuais e prefetch de uma entrega. A decisão
ocorre sob o [bloqueio do pagamento](../../internal/payments/store.go).
O serviço registra em conjunto a transição, o resultado da deduplicação
e a evidência antes da confirmação. O estorno não publica um evento de
resultado. Uma publicação incerta da autorização preserva essa decisão.

A chave é o UUID do comando. Para versão e tipo válidos, o pagamento de
destino define o conteúdo. Uma mudança de correlação por si só não tem
efeito de negócio. Os registros expiram juntos ao encerrar a instância.
Não há remoção por tempo, persistência entre reinicializações nem garantia
de entrega exatamente uma vez.

<a id="evidence"></a>
## Consulte tentativas e efeitos

Use um token de teste separado e novo de 64 caracteres hexadecimais
minúsculos como credencial Bearer e envie `X-Correlation-ID` nas duas rotas
de teste. Nunca use a credencial de pagamento. Sem o consumidor essas rotas
ficam indisponíveis. Use UUIDs minúsculos e omita parâmetros de consulta.

| Requisição | Resposta esperada |
|---|---|
| `GET /test/rabbitmq/commands/{id}` | 404 `COMMAND_NOT_FOUND` antes do processamento. Depois, 200 com `commandId`, `effects` e `attempts` em ordem. Compare com o [exemplo de reentrega](../../contracts/rabbitmq-examples.json). |
| `POST /test/rabbitmq/commands/{id}/fault` | Programe a falha para um ID novo antes de enviar. Use JSON `{"fault":"redeliver"}` ou `{"fault":"exhaust"}`. Espere 204 uma vez e 409 `COMMAND_EXISTS` ao reutilizar. |

Cada tentativa informa a sequência, o indicador de reentrega do consumidor,
o resultado e o ID do pagamento validado. O registro omite mensagens brutas e
correlações. Um UUID inválido de comando não deixa registro. Os primeiros
1.024 IDs, inclusive reservas de falha, mantêm suas vagas. No limite, o serviço
rejeita novos comandos e as requisições para novos IDs retornam 503
`COMMAND_LIMIT`. Mais de 16 tentativas para um ID tornam a evidência
incompleta. O GET retorna 503 `EVIDENCE_OVERFLOW`. Descarte a pilha em
ambos os casos.

<a id="failure"></a>
## Distinga reentrega de rejeição

Compare as [verificações independentes](rabbitmq-run.md#commands) com os
casos a seguir. Use novos IDs exceto quando a repetição ou o conflito
exigir reutilização. A confirmação só comprova o resultado no broker.

| Caso | Resultados do consumidor em ordem | Transições aplicadas por ID | Mensagens na fila de rejeitadas por esta ação |
|---|---|---|---|
| Dois envios explícitos idênticos | `APPLIED`, `DUPLICATE`, ambos os indicadores falsos | 1 | 0 |
| Mesmo ID após sucesso, outro destino | `ID_CONFLICT` depois das tentativas anteriores | 1 preservada, sem alteração no novo destino | 1 |
| Novo ID para pagamento estornado, recusado ou ausente | `ALREADY_REFUNDED`, `NOT_AUTHORIZED` ou `PAYMENT_NOT_FOUND` | 0 | 1 |
| Versão incompatível ou corpo malformado | `INVALID_COMMAND`, sem ID de pagamento na evidência | 0 | 1 |
| Um envio com `redeliver` | `APPLIED`, `DUPLICATE`, segundo indicador verdadeiro | 1 | 0 |
| Um envio com `exhaust` | `RETRY`, `EXHAUSTED`, segundo indicador verdadeiro | 0 | 1 |

A primeira falha fecha o canal após o efeito e antes da confirmação.
O consumidor abre outro canal na mesma conexão. A segunda falha simula
um erro transitório antes do processamento e permite um único retorno à
fila. Toda falha definitiva gera rejeição sem retorno à fila. Comandos
com falha repetidos preservam a rejeição. Confira o indicador do consumidor
junto com o número de envios e a sequência de tentativas. O indicador do
observador descreve apenas a entrega ao próprio observador.

Para cada rejeição, use o leitor dedicado de `payment.refunds.dead`.
Confira a identidade e o corpo originais na rota de rejeição. Localize
a entrada de `x-death` para `payment.refunds` e `rejected`, com contagem 1.
Verifique nela a exchange e a chave de roteamento originais. Essa contagem
mede os encaminhamentos por rejeição, mesmo após duas tentativas. Uma cópia
em outro vínculo não comprova o recebimento na fila final. Uma fila clássica
pode perder uma mensagem rejeitada se a exchange, o vínculo ou o destino
estiver indisponível. A ausência de recebimento faz a verificação falhar.
Não existe publicação alternativa.
