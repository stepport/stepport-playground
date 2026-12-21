<a id="overview"></a>
# Execute verificações isoladas do RabbitMQ

Na raiz do repositório, use Go 1.26, Python 3.12 e Docker Compose v2
com `--wait`. O [script](../../scripts/rabbitmq.py) compila o serviço local
e monta a imagem do [broker](../../rabbitmq/Dockerfile) sem publicar imagens.
O [cliente AMQP](../../rabbitmq/profile_test.go) usa apenas protocolos públicos.
Você dispensa a instalação do StepPort e o uso de um broker externo.

```sh
python3 -B scripts/rabbitmq.py
```

Primeiro, o script verifica credenciais duplicadas e força o esgotamento do
prazo de prontidão. Ele desfaz a inicialização parcial, inicia dois projetos
independentes e confirma que as entregas ficam isoladas mesmo com publicações
na mesma rota nos dois projetos. Também verifica operações negadas. O broker
deve aceitar conexões e informar os [vínculos configurados](rabbitmq.md#profile)
antes da inicialização do serviço.

O cliente assina a fila antes de cada requisição HTTP. Ele verifica uma
autorização de 1250 centavos, uma recusa de 9999 centavos, um valor zero
inválido e a repetição conforme o [contrato de eventos](rabbitmq.md#authorization).
Cada observação dura dois segundos. O script confere os dois históricos HTTP e
o resultado de uma única publicação no log do serviço. No outro projeto, ele
repete a autorização e a requisição com a mesma chave sem um vínculo
correspondente. Mesmo com o leitor ativo, a fila sem vínculo não recebe
mensagens e o broker devolve a publicação obrigatória.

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
  for role in APP PROVISIONER REFERENCE OBSERVER COMMAND; do
    export "PLAYGROUND_RABBITMQ_${role}_PASSWORD=$(openssl rand -hex 32)"
  done
  export PLAYGROUND_RABBITMQ_REFERENCE=on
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
por meio de `PLAYGROUND_RABBITMQ_URL`.

| Função | Escopo nesta execução |
|---|---|
| `provisioner` | Gerencia recursos com o prefixo `payment.` neste virtual host |
| `app` | Publica em `payment.events`, com acesso de leitura reservado para `payment.refunds` |
| `reference` | Lê somente `payment.reference` |
| `observer` | Cria filas exclusivas com nomes gerados pelo servidor, vincula essas filas a `payment.events` e lê suas mensagens |
| `command` | Publica somente em `payment.commands` |

Use o assinante independente de referência para comprovar o roteamento sem um
vínculo de teste. Nunca vincule observadores aos comandos. As rotas de comandos e
rejeições estão provisionadas para o [futuro consumidor](rabbitmq.md#refund).
O broker limita cada mensagem a 1 MiB. Seus dados, cookie e definições geradas
ficam em armazenamento temporário na memória. Use AMQP sem criptografia apenas
em uma máquina local confiável, use dados descartáveis e nunca compartilhe
variáveis de ambiente, a configuração renderizada do Compose ou a saída da
inspeção de contêineres. O script fecha as conexões e remove apenas os próprios
projetos em caso de sucesso, falha ou esgotamento de prazo.
