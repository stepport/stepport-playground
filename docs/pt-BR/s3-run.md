<a id="overview"></a>
# Verifique o acesso ao S3 localmente

Use a versão de correção mais recente do Go 1.26, um compilador C para o
detector de condições de corrida, Python 3.12 e Docker Compose v2 com
`--wait` em um sistema POSIX. Use um daemon Docker local
confiável e dados sintéticos. O build pode baixar imagens e módulos Go
públicos. As verificações dispensam conta e credenciais da AWS e não
fazem chamadas à AWS.

Na raiz do repositório, use um terminal sem as variáveis `PLAYGROUND_S3_*`,
`AWS_ENDPOINT_URL` e `AWS_ENDPOINT_URL_S3` definidas.

```sh
python3 -B scripts/s3.py
```

O [script](../../scripts/s3.py) confere se a simulação
rejeita segredos repetidos e [remove o projeto iniciado parcialmente](#cleanup)
após provocar uma falha na inicialização.
Em seguida, adiciona a [configuração do S3](../../compose.s3.yaml) ao
[ambiente padrão](../../compose.yaml) em dois projetos descartáveis com
portas aleatórias em loopback. Cada um tem seu próprio bucket em memória,
prefixo e credenciais. Os projetos rodam ao mesmo tempo. A CI executa o
comando duas vezes com projetos novos. O ambiente padrão permanece intacto.

Antes que o [cliente de teste](../../s3fixture/probe_test.go) faça as
requisições assinadas ao S3, o script exige que `GET /health` retorne 204
na simulação e 200 no Playground. O serviço valida a configuração ao iniciar.

<a id="publication"></a>
## Confira a contagem do momento da solicitação

Em cada projeto, o [cliente HTTP](../../s3fixture/reports_test.go) guarda
cada ID distinto e confere o `Location` relativo da resposta 202. Para cada
tarefa com estado `COMPLETED`, use a identidade de leitura para buscar
`<prefix>reports/{id}.json` diretamente. Compare o ID original,
os [bytes exatos e os metadados](s3.md#object) com os
[pagamentos conhecidos](s3.md#snapshot) no momento da solicitação.

1. Envie `POST /reports` antes de criar pagamentos. Espere a contagem **0**.
2. Crie pagamentos de 1250 e 9999 centavos em BRL. Conte as duas respostas
   201, inclusive a recusa. Envie `POST /reports?mode=hold`. Confira
   `PENDING`, 404 `NoSuchKey` e zero gravações antes e depois do pagamento de 2000.
3. Retenha outro relatório após o terceiro pagamento. Libere apenas o primeiro
   com um PUT vazio para seu `Location` antes de seis segundos. Espere 204
   e a contagem **2** tanto no HTTP quanto no S3. Um segundo PUT separado deve
   retornar 409 `REPORT_NOT_PENDING`. A outra tarefa deve continuar pendente.
4. Confira se um modo inválido retorna 400 sem criar tarefa e se `mode=fail`
   termina em `FAILED`. Solicite um novo relatório automático. Espere **3**
   em sua própria chave e ainda **2** no primeiro relatório retido.
5. Deixe a segunda retenção expirar. Espere `FAILED` e 409 na tentativa de
   liberação tardia. Ambas as falhas omitem a contagem e deixam as chaves
   ausentes sem tentativas de gravação.

As tarefas automáticas e as de falha têm um atraso de 150 ms. Consulte o
estado apenas com GET, começando imediatamente e aguardando 50 ms entre
leituras por até três segundos. Para observar a expiração, espere primeiro
o tempo restante até completar seis segundos após o 202 da segunda retenção.
O cancelamento interrompe o teste. Cada verificação no S3 faz uma leitura.
A ausência descreve apenas aquele instante.

Cada tarefa elegível faz uma única gravação condicional com prazo de 500 ms.
O serviço mantém a tarefa pendente enquanto aguarda a confirmação e permite
consultar o estado nesse intervalo. O encerramento cancela gravações em curso.
Se a resposta se perder, pode existir um objeto mesmo que a tarefa falhe.
[Confira a chave](s3.md#outcomes) antes de concluir o que ocorreu. Nunca
repita a gravação para resolver a dúvida.

Execute os [testes com relógio virtual](../../internal/payments/s3_test.go)
para liberar duas tarefas logo antes da expiração, concluir as gravações em
ordem inversa e conferir o encerramento com uma tarefa retida ou uma
gravação em curso.

```sh
go test -race -count=1 ./internal/payments -run '^TestS3'
```

<a id="attempts"></a>
## Conte as gravações por chave

Somente `report-setup` pode ler `protected/sentinel` fora do prefixo da execução.
Assine o `GetObject` da sentinela com o header opcional `X-Fixture-Report-Id`
contendo o ID original do 202. Espere um único header de resposta
`X-Fixture-Report-Attempts` para `<prefix>reports/{id}.json`.
A [simulação local](../../s3fixture/store.go) conta os PUTs autenticados do
gravador antes de verificar permissões e pré-condições, inclusive repetições
recusadas. As chaves com falha programada e as tentativas de gravação
compartilham o limite de 128 IDs de relatório distintos. Novos comandos de
preparação para outras chaves falham com 503. Se o gravador exceder esse
limite, as consultas por chave também falham com 503 para evitar contagens
incorretas. Esses headers são evidências do teste
local e ficam fora das APIs da AWS e do Playground.

Espere uma tentativa por chave publicada mesmo após GETs repetidos, uma
liberação em conflito e a exclusão. Consulte o estado após a limpeza.
A chave deve continuar ausente e a sentinela intacta. Antes dos testes
de falha, espere que `X-Fixture-Writer-Attempts` totalize
três e que `X-Fixture-Objects` passe de três para zero. O script confere
nos registros das duas dependências se houve exatamente três consultas
ao cliente e três chamadas ao banco por projeto.

<a id="faults"></a>
## Confira o resultado de gravações com falha e verifique a recuperação

Use o [teste de falhas](../../s3fixture/faults_test.go) apenas com a
simulação local. Os controles exigem uma requisição assinada pela identidade
de preparação no mesmo projeto. Nunca os envie à AWS. Execute
`python3 -B scripts/s3.py` duas vezes. Em cada um dos dois projetos
simultâneos, repita os passos a seguir para cada linha da tabela.

1. Envie um único `POST /reports?mode=hold`. Guarde o ID do 202. Confira
   `NoSuchKey` e zero tentativas na chave exata do relatório.
2. Como `report-setup`, envie um único `PutObject` vazio para a sentinela
   existente em `protected/sentinel` com `If-Match: *`. Inclua na assinatura
   `X-Fixture-Report-Key: <prefix>reports/{id}.json` e
   `X-Fixture-Report-Fault` com o modo abaixo. Espere 200. O comando preserva
   a sentinela protegida. Uma chave que já teve falha programada ou tentativa
   de gravação retorna 412, mesmo após a exclusão. Prefixo ou segredo de
   outro projeto retorna 403.
3. Consulte as [evidências de preparação](#attempts) com o ID original.
   Espere `X-Fixture-Report-Outcome: armed`, zero tentativas e estado
   `PENDING` no HTTP. Confirme a ausência de novo, exceto para a cópia da
   colisão. Libere uma única vez antes de seis segundos. Espere 204 e
   [consulte com GET](#publication) por até três segundos. As três tarefas
   devem retornar 200 com o ID original, `FAILED` e sem `count`.

| Modo | Resposta ao gravador | `X-Fixture-Report-Outcome` | Verificação com a identidade de leitura separada |
|---|---|---|---|
| `deny` | 403 antes da gravação | `denied` | Espere 404 `NoSuchKey` nesse instante. |
| `collision` | 412 `PreconditionFailed` | `conflict` | A preparação copia a sentinela do projeto para a chave do relatório. Compare bytes, tamanho, tipo e metadados antes da liberação e após a falha. |
| `lost-ack` | Conexão encerrada após a gravação, antes dos headers da resposta | `lost-ack` | Verifique o [objeto completo](s3.md#object) com o ID original e a contagem 3. |

O primeiro PUT autenticado do gravador consome o controle. Uma tentativa
inválida pode deixar `unexpected`, o que faz a verificação falhar. Exija
uma única tentativa por chave, inclusive após a recuperação. A perda da
confirmação deixa o resultado incerto para o gravador. Só a leitura
independente comprova o que está visível. Nunca deduza ausência a partir
de `FAILED` nem repita a gravação.

Após cada falha, solicite outra tarefa automática. Espere um ID distinto,
`COMPLETED` e contagem 3 no HTTP e no S3. Antes da limpeza, confira outra
vez o ID com falha, sua chave original e a contagem total de objetos.
Nesse momento só podem existir no prefixo o objeto da recuperação e,
conforme o caso, a cópia da sentinela ou o relatório gravado. Exclua essas
chaves da execução e confirme a ausência. Antes dos testes de permissão,
espere nove tentativas de gravação, zero objetos no prefixo e nenhum
pagamento ou chamada adicional às dependências. Os [testes da simulação](../../s3fixture/write_fault_test.go)
também verificam gravações simultâneas e o uso único dos controles.

<a id="integrity"></a>
## Detecte relatórios incorretos

Execute `python3 -B scripts/s3.py` duas vezes na raiz do repositório.
Em cada projeto novo, o verificador calcula os [bytes esperados](s3.md#object)
a partir do ID original da solicitação e dos [pagamentos conhecidos](s3.md#snapshot).
Confere os campos JSON, os bytes exatos, o tamanho, o SHA-256, o tipo de
conteúdo e os metadados em uma única leitura limitada com `GetObject` por
comparação. Mesmo um relatório válido deve falhar quando comparado com
outra solicitação.

A [identidade de preparação](#roles) cria objetos descartáveis em
`<prefix>controls/<case>/reports/<id>.json` com o ID do relatório retido.
Uma cópia inalterada com contagem 2 deve passar. Teste cada alteração
separadamente.

| Caso | Única alteração | Resultado esperado |
|---|---|---|
| `reordered` | Troque a ordem dos campos JSON. | Mesmos valores e tamanho, bytes e digest diferentes. |
| `stale-id` | Use o ID de outra tarefa no corpo. | Relatório incorreto apesar dos metadados corretos. |
| `wrong-count` | Troque 2 por 3 no corpo. | Contagem incorreta com o mesmo tamanho. |
| `truncated` | Remova o `}` final. | Corpo menor e JSON incompleto. |
| `content-type` | Defina `Content-Type` como `text/plain`. | Tipo incorreto apesar dos bytes corretos. |
| `missing-metadata` | Omita `report-version`. | Falta um metadado obrigatório. |
| `changed-metadata` | Defina `report-id` com o ID de outra tarefa. | Metadados incorretos apesar dos bytes corretos. |

A identidade de leitura deve obter todos os objetos de controle com sucesso.
O verificador deve rejeitar os sete objetos alterados. A identidade de
limpeza remove cada controle separadamente. O verificador confere novamente
os três relatórios publicados antes da exclusão. Os controles aumentam
temporariamente a contagem de objetos da execução sem acrescentar tentativas
de gravação do serviço, consultas ao cliente ou chamadas ao banco.

<a id="configuration"></a>
## Confira a configuração de inicialização

Deixe o script gerar os valores. Qualquer variável `PLAYGROUND_S3_` no
ambiente do serviço, mesmo vazia, ativa o perfil. O serviço exige as cinco
configurações abaixo e rejeita nomes desconhecidos com esse prefixo antes
de aceitar requisições.

| Configuração do serviço | Valor obrigatório |
|---|---|
| `PLAYGROUND_S3_ENDPOINT` | `http://s3:9000` dentro do projeto |
| `PLAYGROUND_S3_REGION` | `us-east-1` |
| `PLAYGROUND_S3_BUCKET` | `playground-reports` |
| `PLAYGROUND_S3_PREFIX` | `runs/`, 32 caracteres hexadecimais minúsculos aleatórios e `/` no final |
| `PLAYGROUND_S3_WRITER_SECRET` | 64 caracteres hexadecimais minúsculos aleatórios, com valor diferente de `PLAYGROUND_TOKEN` |

Mantenha separados os perfis de Redis, PostgreSQL e RabbitMQ. Combinações de
perfis, configurações parciais, caminhos ambíguos e alterações do endpoint
com variáveis como `AWS_ENDPOINT_URL` ou `AWS_ENDPOINT_URL_S3` impedem a
inicialização. O cliente usa a porta de loopback do projeto e credenciais
explícitas de teste. As chamadas ao S3 ignoram configurações da AWS
do ambiente, serviços de metadados e proxies. Cada chamada tem prazo de
500 ms, com redirecionamentos e novas tentativas automáticas desativados.

<a id="roles"></a>
## Verifique as quatro identidades

A simulação recebe o mesmo prefixo e segredo de escrita, além de
`PLAYGROUND_S3_READER_SECRET`, `PLAYGROUND_S3_SETUP_SECRET` e
`PLAYGROUND_S3_CLEANUP_SECRET`. Use quatro segredos aleatórios distintos
com o mesmo formato. A aplicação recebe apenas o segredo de escrita.

| ID de acesso sintético | Operações permitidas | Escopo das chaves |
|---|---|---|
| `report-writer` | `PutObject` com `If-None-Match: *` | Sob `<prefix>reports/` |
| `report-reader` | `GetObject` | Sob `<prefix>` |
| `report-cleanup` | `DeleteObject` | Sob `<prefix>` |
| `report-setup` | `PutObject` com `If-None-Match: *` e `GetObject` | `protected/sentinel` |
| `report-setup` | [Programar uma falha](#faults) com `PutObject` vazio e `If-Match: *` | `protected/sentinel` |
| `report-setup` | Apenas `PutObject` com `If-None-Match: *` | `<prefix>controls/<case>/reports/<id>.json` |

Os nomes dos controles seguem `[a-z-]+` e os IDs seguem `[A-Za-z0-9_-]{1,64}`.
A identidade de preparação não pode escrever diretamente nas chaves de relatório do
serviço nem ler os controles. A identidade de escrita não pode criar controles.

Nos dois projetos, a identidade de escrita cria `<prefix>reports/probe.json`.
Uma segunda gravação nessa chave deve retornar 412. A identidade de leitura
confere os bytes originais, o tamanho, o tipo de conteúdo e os metadados.
O cliente espera 403 ao listar o bucket, executar operações sem permissão
ou usar o prefixo ou o segredo de leitura do outro projeto.

Depois que a identidade de limpeza exclui o objeto de teste, a de leitura
confere o 404 `NoSuchKey`. Um 404 `NoSuchBucket` indica um bucket incorreto.
Um 403 não comprova ausência. A identidade de preparação lê a sentinela
protegida antes e depois das verificações para confirmar que continua intacta.
Espere exatamente 15 PUTs autenticados da identidade de escrita por projeto,
incluindo as recusas. Nove vêm das tarefas de relatório e seis dos testes
de permissão. A leitura final da sentinela também deve indicar zero objetos
no prefixo da execução.

<a id="compatibility"></a>
## Verifique a revisão para o StepPort Go

A [CI](../../.github/workflows/playground.yml) executa os testes usuais de
HTTP e notificações em um job separado do S3 local. Execute o comando do
[início deste guia](#overview) duas vezes. Cada execução exige a aprovação
de todos os controles nos dois projetos e exibe o tempo desde a compilação
do cliente de teste até o fim da limpeza. Em uma cópia limpa com histórico
completo e `sha256sum` do GNU, execute também as verificações a seguir.

```sh
git rev-parse HEAD
head -n 1 s3fixture/Dockerfile
sha256sum s3fixture/Dockerfile s3fixture/go.mod s3fixture/go.sum s3fixture/main.go s3fixture/store.go | sha256sum
git diff --exit-code 4b892b40162337d4649e880e1848f143f444e2dc -- contracts/payments.json contracts/examples.json
go test -race -shuffle=on -count=5 -run '^TestS3(Configuration|DisabledReport)$' ./cmd/playground
go test -race -shuffle=on -count=5 -run '^TestS3Report(WriteBoundary|SkipsUnsuccessfulJobs)$' ./internal/payments
python3 -B scripts/smoke.py
python3 -B scripts/postgresql.py
python3 -B scripts/redis_replay.py
python3 -B scripts/redis_reports.py
python3 -B scripts/rabbitmq.py
python3 -B scripts/check_docs.py --base origin/main
python3 -B scripts/build_image.py v0.1.0 --revision "$(git rev-parse HEAD)"
```

O diff compara o contrato e os exemplos HTTP com o último commit antes do
ciclo do S3. Com o S3 desativado, um relatório retido deve ser concluído
após a liberação e consultas repetidas devem mostrar a mesma contagem.
Um servidor em loopback que simula os endpoints da AWS configurados no
ambiente deve receber zero requisições. Os [testes com relógio virtual](../../internal/payments/s3_test.go)
verificam que tanto o desligamento quanto o fechamento do handler cancelam
um PUT em andamento antes do prazo. O build verifica o serviço de forma
independente sem publicar imagem.

Após o merge, registre o SHA completo da `main` na
[issue #82](https://github.com/stepport/stepport-playground/issues/82)
com as URLs das execuções bem-sucedidas do [serviço](https://github.com/stepport/stepport-playground/actions/workflows/playground.yml)
e da [documentação](https://github.com/stepport/stepport-playground/actions/workflows/docs.yml).
Inclua as duas durações e o resumo do job do S3 com as versões das ferramentas,
o digest fixado da imagem de compilação e o SHA-256 dos arquivos usados no
build da simulação. A imagem local do serviço tem seu próprio ID.
[Fixe o SHA integrado](index.md#isolation) só após verificar ambas as
execuções desse commit. Os resultados abrangem apenas a [simulação local](#limits).
Registre separadamente qualquer observação feita na AWS.

<a id="limits"></a>
## Entenda os limites da simulação

[Fixe o commit testado do Playground](index.md#isolation) para reproduzir a
[simulação](../../s3fixture). O [Dockerfile](../../s3fixture/Dockerfile)
usa o mesmo digest da imagem Go que o build do serviço. O
[módulo Go separado](../../s3fixture/go.mod) e as [somas de verificação](../../s3fixture/go.sum)
fixam as versões do cliente S3 do AWS SDK for Go v2 (`service/s3` v1.119.4)
e do assinador SigV4 para as verificações locais.

Use requisições com o bucket no caminho (`/bucket/key`), assinatura SigV4
nos headers e SHA-256 do corpo. Mantenha a diferença entre relógios em
até cinco minutos. O cliente de teste usa `WhenRequired` para o cálculo e
a validação de checksums pelo SDK. A simulação aceita apenas as operações
acima, com `x-id` opcional correspondente à operação. Use chaves de relatório
sem ambiguidades. A simulação rejeita segmentos vazios, `.`, `..` e formas
de codificação não canônicas no caminho, como uma barra codificada.
Cada projeto comporta
até 128 objetos com até 64 KiB de dados e 2 KiB de metadados do usuário
por objeto.

A simulação não oferece listagem do bucket, avaliação de políticas do IAM,
TLS, versionamento, upload multipart ou armazenamento persistente.
Sem `s3:ListBucket`, a AWS pode retornar 403 para uma chave ausente.
Verifique as [permissões](s3.md#outcomes) separadamente
antes de tirar conclusões sobre um bucket real.

Administradores do Docker podem ver as configurações dos contêineres.
Mantenha o rastreamento do shell desativado. Nunca compartilhe o conteúdo
do ambiente, a saída de `docker inspect`, a configuração renderizada do
Compose, segredos, tokens, headers assinados, query strings ou corpos de
objetos. Use apenas credenciais descartáveis sobre HTTP local.

<a id="cleanup"></a>
## Remova apenas os seus projetos

O script força um timeout na verificação de prontidão e envia um SIGTERM
a si mesmo durante a inicialização parcial. Em caso de sucesso, falha,
timeout ou interrupção, executa `docker compose down --volumes --rmi local`
para cada projeto e usa o rótulo do projeto para
[verificar se sobraram contêineres, redes e volumes](../../scripts/compose_checks.py).

Um SIGKILL ou uma indisponibilidade do Docker pode interromper a limpeza.
Quando o Docker estiver disponível, compare a saída de `docker compose ls --all`
com os nomes completos dos projetos exibidos na sua execução interrompida.
Antes de remover cada projeto, confira o diretório do repositório e se a
execução terminou. Nunca faça uma limpeza global em um host Docker compartilhado.

Na raiz do mesmo repositório, execute este exemplo em Bash com OpenSSL uma
vez por projeto confirmado. Os valores novos permitem ao Compose interpretar
a configuração sem recuperar segredos nem iniciar contêineres.

```bash
(
  set -eu
  set +x
  read -r -p 'Verified project name > ' project
  [[ "$project" =~ ^s3-[0-9a-f]{32}$ ]] || exit 1
  export PLAYGROUND_S3_PREFIX="runs/$(openssl rand -hex 16)/"
  for role in WRITER READER SETUP CLEANUP; do
    export "PLAYGROUND_S3_${role}_SECRET=$(openssl rand -hex 32)"
  done
  docker compose --env-file /dev/null -p "$project" \
    -f compose.yaml -f compose.s3.yaml down --volumes --rmi local
)
```

Para voltar ao [ambiente padrão](index.md#run), use apenas `compose.yaml`.
