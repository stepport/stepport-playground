<a id="overview"></a>
# Verifique metadados e progresso dos pagamentos

Use um [ambiente local](index.md#run) novo e as variáveis de shell da
[criação](index.md#payment). Todas as leituras e escritas exigem um token
Bearer e um ID de correlação. Somente OPTIONS retorna metadados públicos da
rota. Estes exemplos não fazem cobranças nem enviam notificações.

<a id="validators"></a>
## Revalide e atualize um pagamento

GET e HEAD em `/payments/{id}` incluem uma ETag forte da representação
selecionada, `Cache-Control: private, no-cache` e `Vary: Accept`. A tag é o
SHA-256 hexadecimal, entre aspas, dos bytes exatos do JSON, incluindo a
quebra de linha final. HEAD retorna os mesmos metadados sem corpo. Com
`If-None-Match`, uma correspondência fraca ou forte retorna 304 com o
validador, a política de cache e o header Vary, sem corpo.

PATCH compara `If-Match` com a tag do **JSON completo** atual enquanto
mantém o bloqueio de escrita. Duas edições diferentes disputando a mesma
tag válida produzem um 200 com a representação vencedora e um 412
`PRECONDITION_FAILED`. A escrita rejeitada preserva a vencedora. O 200
inclui a nova ETag e a política de cache. Omitir a precondição preserva
a edição incondicional. Uma edição que mantém os mesmos bytes conserva a tag.

```sh
url="$base/payments/$id"
etag=$(curl -fsSI "$url" -H "$auth" -H "$trace" | tr -d '\r' | awk 'tolower($1)=="etag:" { print $2 }')
curl -i "$url" -H "$auth" -H "$trace" -H "If-None-Match: $etag"
curl -i -X PATCH "$url" -H "$auth" -H "$trace" -H "If-Match: $etag" \
  -H 'Content-Type: application/json' -d '{"description":"Winner"}'
curl -i -X PATCH "$url" -H "$auth" -H "$trace" -H "If-Match: $etag" \
  -H 'Content-Type: application/json' -d '{"description":"Stale"}'
```

As duas condições aceitam uma lista de tags entre aspas separadas por
vírgulas ou um único `*` para qualquer pagamento existente. Uma tag fraca
nunca satisfaz If-Match. Condições malformadas retornam 400 `INVALID_REQUEST`
em registros existentes. A exclusão elimina a representação e requisições
posteriores retornam 404. Um estorno bem-sucedido altera o status e ambas
as tags. Repetir uma criação idempotente retorna o corpo e o Location
originais independentemente dos validadores atuais. Consulte o registro
atual antes de editá-lo.

<a id="metadata"></a>
## Escolha a representação e confira o acesso

- O padrão é `application/json`. Solicite
  `application/vnd.stepport.summary+json` para obter apenas `id` e `status`.
  Editar a descrição preserva a tag do resumo.
- Accept aceita os dois tipos de mídia, `application/*`, `*/*` e pesos
  de qualidade de 0 a 1 com até três casas decimais. Uma correspondência
  específica prevalece sobre um curinga. Empates favorecem o JSON completo.
  Entradas sem suporte são ignoradas. Se nenhum tipo for aceitável, a
  resposta é 406 `NOT_ACCEPTABLE`. POST /payments e PATCH exigem um único Content-Type
  JSON ou retornam 415 `UNSUPPORTED_MEDIA_TYPE`.
- OPTIONS no mesmo caminho retorna 204 com Allow para GET, HEAD, PATCH,
  DELETE e OPTIONS, mesmo que o pagamento não exista. A verificação prévia
  de CORS permite GET de `https://client.example` com Authorization e
  X-Correlation-ID. Outras origens, métodos ou headers solicitados retornam
  403 `CORS_FORBIDDEN`. GET e HEAD usam a mesma origem permitida fixa.
  A [fixture de cookies](index.md#transport) permanece separada.

O [perfil local OpenAPI 3.1](../../contracts/payments.json) descreve
respostas selecionadas de GET e PATCH. Use os [exemplos sintéticos](../../contracts/examples.json)
para verificar dados válidos, propriedade ausente, tipo incorreto e estados desconhecidos.

<a id="pages"></a>
## Leia páginas limitadas

GET `/payments` continua retornando uma lista ordenada até que se informe
`limit` de 1 a 50. Com o limite, leia `items` em ordem crescente de UUID
e envie o valor opaco de `nextCursor` em `cursor` na próxima requisição.
Uma string vazia indica o fim, inclusive se a primeira página estiver vazia.

```sh
curl -fsS "$base/payments?limit=1&status=AUTHORIZED&status=DECLINED" -H "$auth" -H "$trace"
```

Mantenha o mesmo limite, customerId e conjunto de filtros de status. É permitido
reordenar ou repetir status. Um token malformado, alterado ou fora do escopo
retorna 400 `INVALID_CURSOR`. Limite ausente ou inválido, parâmetro cursor
duplicado e filtros incorretos retornam 400 `INVALID_REQUEST`. Cada cursor
vale para uma instância do handler e nunca é armazenado. Cada página reflete
o estado atual. As páginas seguintes só incluem IDs posteriores ao último ID
retornado, mesmo se o registro de referência foi removido. Itens novos ou
alterados anteriores a esse ponto ficam de fora.

<a id="reports"></a>
## Consulte um relatório sem reenviá-lo

Um POST vazio em `/reports` retorna 202 com um Location relativo
`/reports/{id}`, um ID e `status` igual a `PENDING`. Leia essa URL apenas
com GET. Use um intervalo limitado entre consultas e um prazo final.
O serviço omite Retry-After. GET retorna 200 para tarefas conhecidas e
não altera o progresso. Interromper a consulta mantém a tarefa ativa.
IDs desconhecidos retornam 404 `REPORT_NOT_FOUND`.

- `mode=complete` (padrão) aguarda 150 ms antes de publicar a contagem do
  momento da submissão. `mode=fail` retorna `FAILED` sem gravar o resultado.
- `mode=hold` aguarda um único PUT vazio na URL de status. Um 204 confirma
  a liberação. A tarefa publica a contagem do momento da submissão, mesmo
  que outros pagamentos tenham chegado antes da liberação. Outra liberação
  ou uma tarefa automática retorna 409 `REPORT_NOT_PENDING`. Sem liberação,
  a tarefa falha após seis segundos.

Com o [cache no Redis](persistence.md#reports) ou o
[perfil separado do S3](s3-run.md#publication), a tarefa fica pendente
durante a gravação. Apenas a confirmação permite retornar `COMPLETED`.
Tanto `PENDING` quanto `FAILED` omitem a contagem. Consulte os
[testes de prazo do Redis](persistence.md#report-timing) e os
[resultados do S3](s3.md#outcomes) para entender o cancelamento e o encerramento.

Execute o cliente do smoke na raiz do repositório. Ele envia um único
POST e aceita apenas um `Location` relativo que corresponda ao ID do corpo
do 202. No mesmo serviço, confirma `PENDING` com GET, libera uma vez com
PUT (204) e consulta a mesma URL com GET por até dois segundos. Outra
tarefa, um redirecionamento ou uma resposta tardia fazem o teste falhar.
A contagem exibida depende dos seus pagamentos. No ambiente descartável
do smoke, o valor esperado é três.

```sh
AUTH="$auth" TRACE="$trace" python3 -B - "$base" <<'PY'
import os, sys
from scripts.smoke import check_report, smoke_opener

headers = dict(os.environ[key].split(": ", 1) for key in ("AUTH", "TRACE"))
count = check_report(smoke_opener(), sys.argv[1], headers)
print("COMPLETED", count)
PY
```

Cada handler permite 32 tarefas pendentes e 128 registros no total. Novas
submissões acima do limite retornam 503 `REPORT_LIMIT`. Registros finais
expiram após dois minutos e a submissão seguinte recupera o espaço. Encerrar
o handler cancela as tarefas pendentes, aguarda todas as rotinas e descarta
os registros. Use `docker compose down` para encerrar o ambiente local e
descartar o estado dos testes.
