<a id="overview"></a>
# Execute verificações isoladas do RabbitMQ

Na raiz do repositório, use Go 1.26, Python 3.12 e Docker Compose v2
com `--wait`. O [script](../../scripts/rabbitmq.py) compila o serviço local
e monta a imagem do [broker](../../rabbitmq/Dockerfile) sem publicar imagens.
O [cliente AMQP](../../rabbitmq/profile_test.go) usa apenas protocolos públicos.
Use um sistema com suporte a SIGTERM e um compilador C para o detector de
condições de corrida do Go. Não é preciso instalar o StepPort nem usar um
broker externo.

```sh
python3 -B scripts/rabbitmq.py
```

Primeiro, o script verifica credenciais duplicadas e força o esgotamento do
prazo de prontidão. Ele envia SIGTERM a si mesmo durante essa inicialização
parcial e verifica a limpeza. Em seguida, inicia dois projetos independentes
e confirma que as entregas ficam isoladas mesmo com publicações
na mesma rota nos dois projetos. Também verifica operações negadas. O broker
deve aceitar conexões e informar os [vínculos configurados](rabbitmq.md#profile)
antes da inicialização do serviço. Os dois históricos do WireMock precisam
estar vazios antes da primeira ação. Antes de enviar pagamentos, o script
registra e chama a rota exclusiva `GET /rabbitmq-ready` no mock de cliente.
Essa chamada verifica o roteamento de requisições comuns com prazo próprio.
O histórico completo deve incluir exatamente essa chamada seguida pelas
consultas esperadas ao cliente. O script nunca apaga o histórico nem tenta
novamente um pagamento que falhou.

O [assinante](../../rabbitmq/replay_test.go) aguarda o registro em
`payment.reference` antes de cada caso. Cada caso usa uma chave nova e conta
todas as entregas na rota em **[0, 2000 ms)**, medidos no assinante com um
relógio monotônico. As ações HTTP precisam terminar dentro desse intervalo.
O assinante continua ativo durante essas ações e verifica o canal novamente
ao final. Desconexão, cancelamento, mais de oito entregas ou prazo excedido
invalidam a evidência. Em um controle separado, um publicador de teste envia
cópias atrasadas com metadados repetidos e alterados. Entregas observadas
depois do intervalo não confirmam nem refutam a contagem dentro dele.

<a id="replay"></a>
## Compare a repetição com evidências independentes

Confira os [campos HTTP e do evento](rabbitmq.md#authorization) de cada caso.
A primeira autorização, a repetição com outra correlação e a tentativa com
valor conflitante compartilham uma chave e um intervalo. As duas primeiras
respostas mantêm o ID e o Location originais. Cada resposta devolve sua
própria correlação, inclusive a 409. Espere uma consulta ao cliente, uma
autorização no banco e uma entrega com a correlação original. Uma segunda
chave deve gerar outro pagamento e outro evento. Para duas requisições
simultâneas, aceite qualquer vencedora e compare a correlação do evento com
a da única chamada correspondente em cada histórico do WireMock. O script
verifica os históricos completos, os IDs dos pagamentos e os registros de
publicação, inclusive nos casos separados de recusa e entrada inválida.

<a id="controls"></a>
## Interrompa uma confirmação pendente

Cada linha começa com uma nova chave e um assinante independente. Espere uma
consulta ao cliente, uma chamada ao banco e uma tentativa de publicação por
linha. Cada repetição usa uma nova correlação e deve devolver o status 201,
o ID e o Location originais.

| Controle | HTTP | Resultado no log | Entregas |
|---|---|---|---|
| Sem vínculo no segundo projeto | 201 e repetição | `unroutable` | 0 |
| Desconexão antes de encaminhar a confirmação | 201 e repetição | `unknown` | 1 |
| Envio de SIGTERM com a confirmação retida | 201 e encerramento normal | `unknown` | 1 |

Apenas os dois últimos casos executam um build local temporário do serviço
com o broker e os mocks do primeiro projeto. Um [proxy de teste](../../rabbitmq/failure_test.go)
aguarda o `basic.ack` do broker na conexão do publicador. Ele fecha essa
conexão ou retém o quadro durante o encerramento até o publicador fechar o
socket. O assinante se conecta diretamente. Em geral, a perda da confirmação
não determina a quantidade de entregas. Esses controles descartam a
confirmação depois do roteamento de propósito. Como o encerramento elimina
as chaves em memória, o caso de desconexão verifica a repetição antes de
encerrar o serviço. A CI executa o comando duas vezes em projetos novos.

<a id="commands"></a>
## Verifique o consumidor de comandos e a fila real de rejeitadas

O [publicador independente](../../rabbitmq/commands_test.go) usa os
pagamentos HTTP verificados nos testes anteriores, inclusive aquele cujo
evento de autorização ficou sem rota. Cada ação envia uma vez. Um leitor
separado assina diretamente `payment.refunds.dead` antes de cada envio
e conta todas as entregas durante o mesmo intervalo de dois segundos dos
testes de eventos. Compare a [matriz de falhas](rabbitmq.md#failure), os
registros de tentativas e o estado do pagamento. Um estorno via HTTP após
o primeiro comando bem-sucedido deve retornar 409. A credencial de pagamento
não pode ler evidências nem programar falhas. Outro projeto não deve
apresentar a mesma evidência.

Após uma entrada malformada, uma versão incompatível e o esgotamento das
tentativas, um novo comando para o pagamento inalterado tem sucesso.
Confira novamente os dois históricos completos dos mocks. O script
interrompe o serviço com SIGTERM e exige encerramento normal em até seis
segundos. Cada broker deve informar exatamente quatro filas vazias e
nenhum consumidor.

O [teste de entrega pendente](../../rabbitmq/commands_test.go) inicia um
consumidor temporário no primeiro broker. O proxy retém `basic.deliver`
e envia SIGTERM antes que o consumidor receba o corpo. Após o encerramento
normal, um leitor substituto deve receber o mesmo comando com o indicador de
reentrega e confirmar o recebimento. Isso verifica a devolução de uma entrega
pendente. A falha separada após o efeito verifica a deduplicação sem encerrar
o processo.

O script consulta os dois brokers novamente, remove cada projeto e usa os
rótulos do Docker para procurar contêineres, redes e volumes remanescentes.
Ctrl+C ou SIGTERM encerra o grupo de processos de teste e aciona a limpeza.
SIGKILL e falhas do daemon do Docker podem impedir a limpeza. Inspecione
apenas o projeto afetado antes de removê-lo. Nunca faça uma limpeza global
em um host Docker compartilhado.

Uma resposta 503 da rota de saúde indica que o consumidor está indisponível.
Reserve cinco segundos para cada etapa de conexão, registro e confirmação
ou rejeição. Apenas a falha deliberada após o efeito reabre um canal.
Inicie um projeto novo depois de uma desconexão inesperada. O encerramento
fecha o socket do consumidor, devolve ao broker as entregas pendentes e
aguarda até dois segundos pela saída do consumidor.

<a id="manual"></a>
## Inicie uma pilha temporária

As verificações padrão, de notificações e de persistência continuam independentes.
Combine o [arquivo adicional](../../compose.rabbitmq.yaml) apenas com
`compose.yaml`. O exemplo em Bash usa OpenSSL e curl. Adicione as verificações do
[pagamento](index.md#payment) e do assinante dentro do subshell após a
verificação de saúde. Ao sair do subshell, o projeto é encerrado e os volumes
e imagens locais de build são removidos.

```sh
(
  set -eu
  export PLAYGROUND_RABBITMQ_RUN_ID="$(openssl rand -hex 16)"
  for role in APP PROVISIONER REFERENCE OBSERVER COMMAND DEAD; do
    export "PLAYGROUND_RABBITMQ_${role}_PASSWORD=$(openssl rand -hex 32)"
  done
  export PLAYGROUND_RABBITMQ_REFERENCE=on
  export PLAYGROUND_RABBITMQ_TEST_TOKEN="$(openssl rand -hex 32)"
  export PLAYGROUND_TOKEN="$(openssl rand -hex 32)"
  export PLAYGROUND_PORT=0 CUSTOMER_PORT=0 BANK_PORT=0 RABBITMQ_PORT=0
  export COMPOSE_PROJECT_NAME="rabbit-$PLAYGROUND_RABBITMQ_RUN_ID"
  export COMPOSE_FILE=compose.yaml:compose.rabbitmq.yaml
  trap 'docker compose down --volumes --rmi local' EXIT
  docker compose up --build --wait --wait-timeout 120
  docker compose port rabbitmq 5672
  base="http://$(docker compose port playground 8080)"
  curl -fsS "$base/health"
)
```

O Compose associa portas dinâmicas à interface de loopback. Use o endereço
informado, AMQP 0-9-1 e o virtual host `run-$PLAYGROUND_RABBITMQ_RUN_ID`.
O script gera 32 caracteres hexadecimais minúsculos para o ID e 64 para cada
senha. As senhas devem ser distintas. Para o controle de falha, defina
`PLAYGROUND_RABBITMQ_REFERENCE=off` em um projeto **novo**. Essa opção omite o
vínculo de eventos. Nunca adicione outro vínculo correspondente nesse teste.

<a id="roles"></a>
## Separe as permissões

O broker importa as [definições](../../rabbitmq/definitions.json) na inicialização.
Cada usuário obtém sua senha de `PLAYGROUND_RABBITMQ_<ROLE>_PASSWORD` com o
nome da função em maiúsculas. O serviço recebe apenas a credencial da aplicação
por meio de `PLAYGROUND_RABBITMQ_URL`. O token separado
`PLAYGROUND_RABBITMQ_TEST_TOKEN` habilita o consumidor e protege os
[controles de teste](rabbitmq.md#evidence). Use um valor diferente de
`PLAYGROUND_TOKEN` e de todas as senhas do broker.

| Função | Escopo nesta execução |
|---|---|
| `provisioner` | Gerencia recursos com o prefixo `payment.` neste virtual host |
| `app` | Publica em `payment.events` e consome `payment.refunds` |
| `reference` | Lê `payment.reference` e `payment.command.reference` para a rota independente `stock.reserve.v1` |
| `observer` | Cria filas exclusivas com nomes gerados pelo servidor, vincula essas filas a `payment.events` ou `payment.dead` e lê suas mensagens |
| `command` | Publica somente em `payment.commands` |
| `dead` | Lê somente `payment.refunds.dead` |

Use o assinante independente de referência para comprovar o roteamento sem um
vínculo de teste. Nunca vincule observadores aos comandos. Mantenha o leitor
de rejeitadas separado dos consumidores da aplicação e dos observadores.
O broker limita cada mensagem a 1 MiB. Seus dados, cookie e definições geradas
ficam em armazenamento temporário na memória. Use AMQP sem criptografia apenas
em uma máquina local confiável, use dados descartáveis e nunca compartilhe
variáveis de ambiente, a configuração renderizada do Compose ou a saída da
inspeção de contêineres. O script fecha as conexões e remove apenas os próprios
projetos em caso de sucesso, falha ou esgotamento de prazo.

<a id="diagnose"></a>
## Diagnostique uma entrega sem o StepPort

Para uma verificação manual, insira estes comandos no [subshell](#manual)
após enviar um [estorno](rabbitmq.md#refund). Defina `command_id` com o UUID
do comando em minúsculas. Desative o rastreamento de comandos do shell.
O curl recebe o token pela entrada padrão.

```sh
curl -sS -w '\nHTTP %{http_code}\n' "$base/health"
printf 'header = "Authorization: Bearer %s"\n' "$PLAYGROUND_RABBITMQ_TEST_TOKEN" |
  curl -sS --config - -w '\nHTTP %{http_code}\n' -H 'X-Correlation-ID: check-refund' \
    "$base/test/rabbitmq/commands/$command_id"
docker compose exec -T rabbitmq sh -ec '
  rabbitmqctl --quiet list_queues -p "run-$PLAYGROUND_RABBITMQ_RUN_ID" \
    name messages_ready messages_unacknowledged consumers'
```

Espere um consumidor em `payment.refunds`. Mensagens prontas sem consumidor
sugerem falha na inicialização ou na conexão. Uma mensagem sem confirmação
ainda está pendente. Em caso de 404 `COMMAND_NOT_FOUND`, confira o virtual
host, a rota e o ID. Repita apenas a leitura dentro da janela de dois
segundos. Compare a sequência das tentativas e a quantidade de efeitos com
a [matriz de falhas](rabbitmq.md#failure). Em caso de rejeição, inspecione
`payment.refunds.dead` com o usuário `dead`. Um leitor inscrito pode já ter
esvaziado a fila. As verificações automatizadas comparam a mensagem rejeitada
real, o estado do pagamento e os históricos, mesmo quando a fila termina vazia.

<a id="rollback"></a>
## Volte ao perfil padrão

Saia do subshell para remover o broker e descartar as credenciais.
Inicie apenas o arquivo base em um projeto novo. Espere `customer`, `bank`,
`playground` e HTTP 200 com status `UP`. As duas rotas de teste ficam ausentes.

```sh
(
  set -eu
  export COMPOSE_PROJECT_NAME="base-$(openssl rand -hex 16)"
  export PLAYGROUND_PORT=0 CUSTOMER_PORT=0 BANK_PORT=0
  export PLAYGROUND_TOKEN="$(openssl rand -hex 32)"
  trap 'docker compose -f compose.yaml down --volumes --rmi local' EXIT
  docker compose -f compose.yaml up --build --wait --wait-timeout 120
  docker compose -f compose.yaml ps --format '{{.Service}}'
  base="http://$(docker compose -f compose.yaml port playground 8080)"
  curl -fsS "$base/health"
  command="$base/test/rabbitmq/commands/00000000-0000-4000-8000-000000000000"
  test "$(curl -sS -o /dev/null -w '%{http_code}' "$command")" = 404
  test "$(curl -sS -o /dev/null -w '%{http_code}' -X POST "$command/fault")" = 404
)
```

<a id="compatibility"></a>
## Reproduza as verificações de compatibilidade

O [job do RabbitMQ](../../.github/workflows/playground.yml) executa o primeiro
comando deste guia duas vezes. Ele procura credenciais, URLs do broker e
marcadores de conteúdo na saída dos testes e nas evidências de pagamento.
Da saída do cliente, exibe apenas nomes e durações dos casos verificados.
Execute as verificações a seguir separadamente em uma cópia limpa com
histórico Git completo.

```sh
git rev-parse HEAD
head -n 1 rabbitmq/Dockerfile
git diff --exit-code 059df078742cc2f49640ec37d2bfdfe51604e161 -- contracts/payments.json contracts/examples.json
python3 -B scripts/smoke.py
python3 -B scripts/redis_replay.py
python3 -B scripts/redis_reports.py
python3 -B scripts/postgresql.py
python3 -B scripts/check_docs.py --base origin/main
python3 -B scripts/build_image.py v0.1.0 --revision "$(git rev-parse HEAD)"
```

O diff compara o contrato e os exemplos HTTP com a última revisão anterior
a este ciclo. O teste de fumaça sem broker inclui notificações e verifica
que os históricos do cliente e do banco permanecem inalterados na repetição
e no estorno HTTP, inclusive no segundo estorno que retorna 409. O teste de
imagem compila localmente o commit selecionado. A versão do exemplo não
gera lançamento nem publicação.

Para fixar a revisão no StepPort Go, use o commit integrado registrado na
[issue de compatibilidade](https://github.com/stepport/stepport-playground/issues/70)
com as execuções do [serviço](https://github.com/stepport/stepport-playground/actions/workflows/playground.yml)
e da [documentação](https://github.com/stepport/stepport-playground/actions/workflows/docs.yml).
Distinga o digest da imagem base do broker no Dockerfile do ID da imagem
local do serviço exibido pelo build. Nenhum deles garante durabilidade após
reinícios. O estado dos pagamentos e os registros de deduplicação ficam em memória.
