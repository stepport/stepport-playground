<a id="overview"></a>
# Verifique os efeitos de um pagamento

Execute as [verificações atuais](#baseline) para comparar as respostas HTTP
com observações independentes em cada banco de dados. O [cache de relatórios
no Redis](#reports) é opcional. A [verificação no PostgreSQL](#decisions)
acompanha duas decisões distintas para o mesmo cliente.

<a id="baseline"></a>
## Execute as verificações atuais separadamente

Na raiz do repositório, use Go 1.26, Python 3.12 e Docker Compose v2
com `--wait`. Execute um comando por vez.

```sh
go test -count=1 -run '^TestRedis(Report)?Configuration$' ./cmd/playground
python3 -B scripts/smoke.py
python3 -B scripts/postgresql.py
python3 -B scripts/redis_replay.py
python3 -B scripts/redis_reports.py
```

Os [testes de configuração](../../cmd/playground/main_test.go) verificam se a
ativação simultânea de perfis de persistência impede a inicialização. O
[teste de fumaça](../../scripts/smoke.py) usa o armazenamento padrão em
memória. Ele verifica a repetição e um relatório com três pagamentos.
Cada script Python cria seu próprio projeto Compose com portas temporárias
e remove os recursos ao sair. Use dados sintéticos, mantenha as credenciais
fora dos logs e repita o teste com um novo projeto.

Os scripts de repetição do PostgreSQL e do Redis criam, cada um, um pagamento
de 1250 centavos em BRL e repetem o mesmo `POST /payments` na mesma instância com a chave de idempotência
original e um novo ID de correlação. Espere duas respostas 201 com o mesmo
ID de pagamento, corpo e `Location`. Cada uma devolve o próprio ID de
correlação. Confira nos históricos do WireMock se houve uma única consulta
ao cliente e uma única autorização no banco para o par de requisições.
O script do PostgreSQL também cria um pagamento recusado antes da repetição.
Somando todos os casos, a execução do PostgreSQL exige cinco consultas ao
cliente, cinco chamadas ao banco e duas notificações. A verificação de
repetição no Redis exige quatro consultas e quatro chamadas ao banco.

| Verificação independente | Evidência após a criação e a repetição |
|---|---|
| [PostgreSQL](../../scripts/postgresql.py) | Consulte todas as criações do cliente de teste como `payment_reader`. A primeira criação registra uma autorização. A segunda registra uma recusa. As duas linhas permanecem inalteradas após a repetição e o conflito. |
| [Redis](../../scripts/redis_replay.py) | Leia a [chave exata da repetição](redis.md#lifecycle) no primário. A criação, a repetição e um conflito de chave preservam o UUID original do pagamento e o mesmo instante de expiração. Após forçar a expiração, a repetição ainda retorna esse pagamento sem recriar a chave. |

Os scripts verificam os valores internamente. Para vê-los, use os exemplos
independentes do [PostgreSQL](postgresql.md#replay) e do [Redis](redis.md#replay).
Registre o ID de cada execução. No Redis, obtenha a hora do servidor antes
do primeiro POST e novamente junto com a leitura. Em milissegundos Unix,
o `PEXPIRETIME` inicial deve estar entre essas duas medições acrescidas de
60.000 ms, incluindo os limites, e ainda no futuro. Nas repetições,
compare os instantes absolutos de expiração.

<a id="reports"></a>
## Verifique relatórios concluídos no Redis

Na raiz do repositório, execute os [testes do serviço](../../internal/payments/redis_report_test.go)
e a [verificação independente](../../scripts/redis_reports.py). Como na
[CI](../../.github/workflows/playground.yml), repita a verificação em um novo projeto.
A cada execução, o script compila o Playground localmente, gera credenciais
novas e usa portas dinâmicas de loopback. Ele remove apenas o próprio projeto
Compose, seus volumes e imagens locais, mesmo após uma inicialização parcial.

```sh
go test -count=1 -run '^TestRedisReport' ./cmd/playground ./internal/payments
python3 -B scripts/redis_reports.py
python3 -B scripts/redis_reports.py
```

A verificação segue o [contrato HTTP de relatórios](semantics.md#reports).
O resultado esperado vem do ID obtido na submissão e dos pagamentos criados
pelo script. As leituras por HTTP e pelo Redis devem corresponder a esse
resultado de forma independente.

1. Crie dois pagamentos em BRL para o [cliente de exemplo](index.md#payment),
   um autorizado de 1250 centavos e um recusado de 9999. Envie um único
   `POST /reports?mode=hold` vazio. Salve o campo `id` do corpo da resposta
   202 como `reportId` opaco. Confira se o `Location` relativo é `/reports/<reportId>`.
   Use o ID sem alterações em `playground:<runId>:reports:<reportId>`.
2. Confirme `PENDING` e a ausência da chave. Adicione um pagamento de 2000 centavos
   e repita as duas verificações. Libere a mesma tarefa uma vez com um PUT
   vazio antes do prazo de seis segundos. O 204 confirma a liberação.
   Consulte apenas a URL original com
   GET por até três segundos. Antes de expor `COMPLETED`, a tarefa tem
   500 ms para conectar, autenticar e confirmar uma única gravação atômica
   com `SET <key> <json> NX PX 120000`.
3. Leia a chave exata e compare o valor decodificado e o resultado HTTP com
   o objeto esperado abaixo, substituindo o ID pelo da tarefa enviada. A
   contagem corresponde aos dois pagamentos presentes no momento da submissão.

```json
{"id":"<reportId>","status":"COMPLETED","count":2}
```

Como `report_reader`, consulte a hora do Redis logo antes da liberação.
Use uma única transação com `GET`, `PEXPIRETIME` e `TIME` no primário para
ler o primeiro resultado. Em milissegundos Unix, a expiração absoluta deve
estar no futuro e entre as duas medições do servidor acrescidas de 120.000 ms,
incluindo os limites. Mais dois GETs HTTP e um segundo PUT (409) devem
preservar o valor exato e a expiração absoluta.

Solicite um relatório automático enquanto a primeira chave ainda estiver
válida. O ID deve ser diferente e a contagem deve ser três tanto por HTTP
quanto no Redis. Consulte o primeiro ID de novo. A contagem deve continuar
em dois e a expiração deve ser a original. Force a expiração apenas da
primeira chave. O GET ainda retorna esse relatório e nem o GET nem o PUT
recriam a chave. Após os testes de falha, confira se o segundo resultado e
sua expiração permanecem iguais. Os históricos completos do WireMock devem
mostrar exatamente as mesmas três consultas ao cliente e três chamadas ao banco.

<a id="report-timing"></a>
### Verifique os prazos e o encerramento

O script envia uma tarefa com `mode=fail` e mantém outra retida sem liberá-la.
Só uma resposta `PENDING` para a mesma tarefa permite outro GET. Cada GET
usa o tempo restante até o prazo medido por um relógio monotônico. Reserve
três segundos para a primeira tarefa e nove para a segunda, já incluídos os
seis segundos de retenção. Ambas devem chegar a `FAILED` sem contagem.
Confira a chave exata antes e depois de um PUT tardio (409). Ela deve estar
ausente nas duas leituras. Esgotar o prazo ou perder a conexão não comprova
que o relatório falhou.

A ausência da chave descreve apenas o instante da leitura. Uma leitura final
também pode ocultar uma segunda gravação rejeitada por `NX`. Os testes em
Go contam diretamente as tentativas de gravação e as tarefas com uma função
de gravação controlada e o relógio virtual de `testing/synctest`. Um
nanossegundo antes do fim do prazo, libere uma tarefa e, em um teste
separado, deixe outra sem liberação. Só a tarefa liberada tenta gravar.
Enquanto a confirmação está bloqueada, as consultas ainda retornam `PENDING`
e não iniciam novas tarefas. O encerramento cancela essa gravação e descarta
a tarefa retida e a automática sem aguardar seus temporizadores. Nenhuma
rotina de relatório continua ativa.

<a id="report-settings"></a>
### Configure o cache opcional de relatórios

O [arquivo adicional do Compose](../../compose.redis-reports.yaml) inclui
um [primário Redis](../../redis/Dockerfile) privado, sem porta publicada nem
persistência. Use dados sintéticos em uma rede de testes confiável. Para
executar o [binário fora do Docker](index.md#external), defina as quatro
variáveis em conjunto. Deixar todas vazias desativa o cache. Configurações
parciais ou a combinação desse perfil com o PostgreSQL ou a
[repetição de pagamentos no Redis](redis.md#configuration) impedem a inicialização.

| Variável do serviço | Valor |
|---|---|
| `PLAYGROUND_REPORT_REDIS_ADDR` | Host e porta do primário, `redis:6379` no Compose |
| `PLAYGROUND_REPORT_REDIS_RUN_ID` | Novo UUID em minúsculas compartilhado com o ambiente Redis de teste |
| `PLAYGROUND_REPORT_REDIS_WRITER_PASSWORD` | Senha de `report_writer`, com permissão apenas para `SET` nas chaves de relatórios desta execução |
| `PLAYGROUND_REPORT_REDIS_TTL_SECONDS` | Segundos inteiros de 1 a 86400, contados a partir da gravação. O script usa 120 |

Forneça apenas ao contêiner Redis `PLAYGROUND_REPORT_REDIS_READER_PASSWORD`
para a conta de leitura restrita `report_reader` e `PLAYGROUND_REPORT_REDIS_FIXTURE_PASSWORD`
para a conta de teste. Gere três senhas distintas de 32 a 64 caracteres
hexadecimais em minúsculas. Mantenha as credenciais e a configuração expandida
do Compose fora dos logs. A validade do cache independe da validade de dois
minutos do status HTTP e dos 60 segundos fixos da repetição de pagamentos.

<a id="report-failures"></a>
### Interprete as falhas

| Caso | Observação exigida |
|---|---|
| Tarefa retida, `mode=fail`, prazo de liberação esgotado ou encerramento antes do envio da gravação | Nenhuma gravação. A tarefa com falha ou prazo esgotado chega a `FAILED`. O encerramento descarta a tarefa. Apenas interromper a consulta mantém a tarefa ativa. |
| Rejeição confirmada da gravação | A tarefa chega a `FAILED` sem novo resultado. Preserve qualquer valor preexistente. |
| Perda da confirmação ou cancelamento após o envio da gravação | Não sinalize sucesso nem repita a gravação. A tarefa chega a `FAILED` se ainda estiver disponível. Pode haver zero ou um resultado. Considere a verificação falha e inspecione a chave exata antes de remover o ambiente. |

Uma leitura negada, incompleta ou com prazo esgotado não comprova ausência.
O script verifica se a conta de leitura está impedida de escrever e se as
contas de leitura e escrita não têm acesso às chaves de outra execução nem
às de pagamentos. Ele verifica um registro alheio ao teste antes de interromper
o Redis. A próxima leitura no Redis deve falhar enquanto o relatório continua
disponível por HTTP. Ao compartilhar resultados, registre o [SHA completo
do commit após o merge](index.md#isolation) e a execução bem-sucedida da CI.

<a id="decisions"></a>
## Verifique duas decisões para o mesmo cliente no PostgreSQL

Execute a [verificação no PostgreSQL](../../scripts/postgresql.py) duas
vezes, como na [CI](../../.github/workflows/playground.yml). Cada execução
cria um projeto Compose separado e registra respostas do serviço de
clientes e do banco para um novo UUID de cliente. Os cinco POSTs usam BRL,
duas chaves de idempotência distintas A e B e um novo ID de correlação por
requisição. Para inspecionar os resultados manualmente, use o
[exemplo independente](postgresql.md#replay).

```sh
python3 -B scripts/postgresql.py
python3 -B scripts/postgresql.py
```

| Ação | Resultado HTTP esperado | Linhas deste cliente | Consultas ao cliente / chamadas ao banco acumuladas |
|---|---|---|---|
| Inicie e envie 0 com A | 400 `INVALID_AMOUNT` | Nenhuma antes ou depois | 0 / 0 |
| Envie 1250 com A | 201 `AUTHORIZED` | Primeiro ID, 1250, autorizado | 1 / 1 |
| Envie 9999 com B | 201 `DECLINED` | Primeira linha e outro ID, 9999, recusado | 2 / 2 |
| Repita 1250 com A | Corpo e `Location` originais do 201 | Mesmas duas linhas | 2 / 2 |
| Envie 9999 com A | 409 `IDEMPOTENCY_CONFLICT` | Mesmas duas linhas | 2 / 2 |

Antes do primeiro POST e após cada ação, `payment_reader` consulta
`id`, `customer_id`, `amount`, `currency` e `status` filtrando apenas pelo cliente,
com `ORDER BY amount, id`. Filtrar pelos IDs retornados ou limitar o número
de linhas pode ocultar uma duplicata. O script compara os dois UUIDs de
pagamento com as respostas 201 e preserva uma linha de outro cliente.

Os históricos completos do WireMock devem mostrar um GET ao serviço de
clientes e um POST ao banco por nova decisão. Cada par leva o ID de
correlação da respectiva criação. As duas requisições ao banco devem
conter o mesmo UUID de cliente e a mesma moeda, primeiro com 1250 centavos,
depois com 9999. A repetição e o conflito preservam os eventos originais.
Nessa sequência, só a autorização dispara uma notificação.

Uma recusa é uma decisão registrada. Uma [falha de gravação](postgresql.md#failures)
após a chamada ao banco retorna 503 `PAYMENT_STORAGE_UNAVAILABLE`. Um
rollback confirmado não acrescenta linha. O script força uma rejeição ao
revogar a permissão de `INSERT`, restaura a permissão e repete a resposta 503
sem nova cobrança ou inserção. Se a confirmação do commit se perder, pode
haver zero ou uma nova linha. Considere a verificação falha e inspecione a
base isolada antes de remover o ambiente.
