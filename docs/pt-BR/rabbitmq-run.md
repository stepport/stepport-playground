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
prazo de prontidão. Ele desfaz a inicialização parcial, inicia dois projetos
independentes e confirma que as entregas ficam isoladas mesmo com publicações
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
segundos. Antes de remover o projeto, consulta o broker para confirmar que
as duas filas de estorno estão vazias e sem consumidores.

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
