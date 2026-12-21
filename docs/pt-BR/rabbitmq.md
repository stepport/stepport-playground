<a id="overview"></a>
# Teste eventos de pagamento com RabbitMQ

O [perfil isolado AMQP 0-9-1](rabbitmq-run.md#overview) publica um evento
quando o serviço registra uma nova autorização. Repetir a chave de
idempotência preserva o resultado HTTP sem publicar novamente.
Os [exemplos versionados](../../contracts/rabbitmq-examples.json) ainda
marcam o contrato completo como proposta. A autorização já está disponível.
O [comando de estorno](#refund) e os [casos de falha](#failure) descrevem
um consumidor futuro. Os estornos via HTTP funcionam de forma independente.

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
| `payment.dead` | `payment.refund.rejected.v1` | Fila de mensagens rejeitadas `payment.refunds.dead` |

Quem provisiona a topologia configura também o envio das mensagens
rejeitadas de `payment.refunds` para `payment.dead` com a chave de rejeição.
Use credenciais temporárias distintas por função, limitadas à execução.
O serviço publica eventos. A fila de estornos fica reservada para o
consumidor. O publicador de teste só pode enviar comandos. Os observadores
leem suas próprias filas exclusivas com nomes gerados pelo servidor.
Nunca vincule um observador à
exchange de comandos nem dispute as entregas da aplicação.

Confira os vínculos e aguarde o registro dos consumidores antes de enviar
qualquer requisição. A verificação de saúde HTTP por si só não garante
essa prontidão. A cada caso automatizado, inicie uma nova observação no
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

1. Crie um pagamento autorizado. Use seu ID no exemplo `refund`. Envie uma
   vez com um novo ID de comando em `messageId`, uma correlação como
   `refund-01` em `correlationId` e as mesmas regras de propriedades e
   headers acima. Registre o resultado da publicação. Nunca reenvie por
   timeout.
2. Repita apenas o `GET /payments/{id}` dentro do prazo. Espere 200, o ID
   original e `REFUNDED`. Confira uma transição aplicada no histórico de
   teste do serviço e nenhuma chamada adicional ao cliente ou ao banco.
   Um estorno posterior por HTTP deve retornar 409 `ALREADY_REFUNDED`.
3. Teste uma repetição explícita em separado. O consumidor registra o ID
   do comando, o tipo, a versão do esquema, o pagamento de destino e o
   resultado de forma atômica com a transição antes de
   confirmar a entrega manualmente. Ele confirma repetições idênticas sem
   reaplicar o efeito. Mantenha os registros durante a vida da instância.
   Limite o armazenamento e recuse novos comandos ao atingir a capacidade,
   sem descartar os IDs ativos.

<a id="failure"></a>
## Distinga reentrega de rejeição

Use casos isolados e um histórico exclusivo de teste com IDs dos comandos,
números das tentativas, indicadores de reentrega e transições aplicadas.
A confirmação ao publicador por si só não comprova o processamento.
Conte as tentativas reais do consumidor de forma independente.

- **Reentrega.** Feche o canal do consumidor uma única vez após aplicar o
  estorno e antes de confirmar a entrega. Retome o consumo. Exija um envio,
  duas tentativas com o mesmo ID, a segunda marcada como `redelivered`, um
  efeito e nenhuma mensagem na fila de rejeitadas.
- **Rejeição.** Envie `unsupported` a `payment.commands` com a versão 2
  do esquema e compare a mensagem rejeitada com `rejected`. Experimente
  também reutilizar o ID com conteúdo diferente e usar um ID novo para
  um pagamento já estornado ou recusado. Rejeite cada comando sem
  recolocá-lo na fila nem aplicar efeito adicional.
- **Esgotamento.** Force uma falha transitória antes de aplicar o efeito.
  Permita um único retorno à fila. Se a segunda tentativa falhar, rejeite
  sem recolocar na fila. Confira zero efeitos e o processamento bem-sucedido
  de um novo comando válido.

Para cada rejeição definitiva, inspecione a própria fila
`payment.refunds.dead` com o leitor dedicado do ambiente de teste.
Espere uma mensagem na rota de rejeição com a identidade e o corpo
originais do comando. Localize a entrada de `x-death` para a fila
`payment.refunds`, motivo `rejected` e contagem 1. Confira a exchange e a
chave de roteamento originais nessa entrada. A contagem mede os
encaminhamentos por rejeição, mesmo após duas tentativas. Uma cópia em
outro vínculo não comprova que a mensagem chegou àquela fila.

Restrinja os históricos de teste e os controles de falha a esta execução,
desative-os por padrão e omita credenciais e corpos brutos dos diagnósticos.
Em caso de timeout, falha ou encerramento, pare os consumidores, feche
canais e conexões dentro de um prazo e remova apenas os recursos deste
projeto, inclusive após inicialização parcial.
