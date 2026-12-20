<a id="overview"></a>
# Progresso de pagamentos em tempo real e arquivos

Inicie o [ambiente local](index.md#run) e use as variáveis do terminal da
[criação de pagamentos](index.md#payment). Todas as rotas abaixo exigem um
token Bearer e `X-Correlation-ID`. Use um `scope` novo por exemplo, com 1 a 64
letras ASCII, dígitos, sublinhados ou hífens. Progresso e exportação usam
escopos separados. Só a liberação do pagamento chama dependências.

<a id="progress"></a>
## Acompanhe e retome um pagamento

1. Envie o JSON normal do pagamento via POST para `/test/progress/{scope}`
   sem chave de idempotência. A resposta 201 traz `{"status":"PENDING"}` e
   um Location. O pagamento ainda não foi criado.
2. Faça GET desse Location, capture o ID do primeiro evento `PENDING`
   completo e desconecte. Reconecte com esse ID em `Last-Event-ID`.
3. Após o heartbeat, faça um único PUT sem corpo na mesma URL. Isso libera
   a autorização com o ID de correlação do PUT e o
   [contrato de pagamento](index.md#contract) habitual. O PUT devolve o
   pagamento ou o erro de criação. Repeti-lo retorna 409 mesmo após uma falha.
4. Leia `PROCESSING` e a decisão uma única vez, nessa ordem. Reconecte
   com o ID final observado e espere um 204.

Execute na raiz do repositório. O exemplo usa 1.250 centavos e espera
`AUTHORIZED`. O smoke descartável usa 9.999 centavos para obter `DECLINED`
e verifica que o banco recebeu uma única chamada. Ele rejeita IDs ausentes
ou de outro escopo, lacunas, duplicatas e eventos incompletos.

```sh
scope=$(python3 -c 'import uuid; print(uuid.uuid4())')
url="$base/test/progress/$scope"
curl -fsS "$url" -H "$auth" -H "$trace" -H 'Content-Type: application/json' -d "$request"
AUTH="$auth" TRACE="$trace" python3 -B - "$url" "$scope" <<'PY'
import os, sys
from urllib.request import Request
from scripts.smoke import checked_open, progress_event, progress_heartbeat, smoke_opener

url, scope = sys.argv[1:]
headers = dict(os.environ[key].split(": ", 1) for key in ("AUTH", "TRACE"))
client = smoke_opener()
with checked_open(client, Request(url, headers=headers), 200, "Read progress", timeout=3) as events:
    progress_heartbeat(events)
    first = progress_event(events, scope, 1, "PENDING")
    print("PENDING", first)

resume = Request(url, headers={**headers, "Last-Event-ID": first})
with checked_open(client, resume, 200, "Resume progress", timeout=3) as events:
    progress_heartbeat(events)
    release = Request(url, headers=headers, method="PUT")
    with checked_open(client, release, 201, "Release payment"):
        print("Released")
    print("PROCESSING", progress_event(events, scope, 2, "PROCESSING"))
    last = progress_event(events, scope, 3, "AUTHORIZED")
    print("AUTHORIZED", last)

done = Request(url, headers={**headers, "Last-Event-ID": last})
with checked_open(client, done, 204, "Resume terminal progress", timeout=3) as response:
    print(response.status)
PY
```

A resposta 200 `text/event-stream` começa com um comentário de manutenção
da conexão e contém até três eventos `payment` com menos de 256 bytes cada.
Os IDs acrescentam `-1`, `-2` e `-3` ao escopo. Junte as duas linhas de dados
com LF para interpretar o JSON. O campo `label` sempre vale `café`. O
servidor divide o primeiro `é` entre escritas. Após `PENDING`, ele aguarda a
decisão e escreve juntos `PROCESSING` e o estado final `AUTHORIZED`, `DECLINED`
ou `FAILED`. Ignore o trecho incompleto `data: incomplete` ao chegar ao fim.
As leituras de rede podem combinar escritas.

Se `Last-Event-ID` estiver ausente ou vazio, a leitura começa no primeiro
evento. Um ID conhecido retoma a partir do evento seguinte. O ID final
retorna 204. IDs desconhecidos, futuros, de outro escopo ou repetidos
retornam 409. Reutilizar um escopo ativo no POST retorna 409. Cada instância
mantém até 128 operações por dois minutos a partir da preparação ou da
liberação. Escopos expirados ou desconhecidos retornam 404. O POST seguinte
remove os expirados. Reiniciar apaga o histórico.

<a id="exports"></a>
## Exporte registros antes da conclusão

Faça GET de `/test/exports/{scope}?format=ndjson` ou use `format=csv`.
Os registros sintéticos fixos independem dos pagamentos armazenados. Um
único filtro opcional `status` aceita `AUTHORIZED`, `DECLINED` ou `REFUNDED`.
O último produz um corpo NDJSON vazio ou apenas o cabeçalho do CSV. O CSV
usa `text/csv; charset=utf-8`, LF e aspas duplicadas.

```csv
id,status,label
pay-1,AUTHORIZED,café
pay-2,DECLINED,"a,b"
pay-3,AUTHORIZED,"say ""hi"""
```

O NDJSON usa `application/x-ndjson` e um objeto por linha com essas chaves.
A primeira linha termina em CRLF e as demais em LF. Ambos os formatos
enviam a primeira linha de dados imediatamente, dividem o primeiro `é`
quando presente e enviam as demais linhas juntas. Leia até o fim antes de
conferir o trailer `X-Record-Count`. Ele exclui o cabeçalho do CSV. Use
`&malformed=true` com NDJSON para truncar o último objeto e omitir a contagem.

Acrescente `&gate=true` para pausar entre a primeira linha de dados e as
seguintes, se houver. Para liberar, faça PUT sem corpo para
`/test/exports/{scope}` sem parâmetros de consulta (204). Uma segunda pausa
ativa no mesmo escopo retorna 409. Uma pausa ausente ou já liberada retorna
404. Cancelar a transferência desfaz a pausa. Quando a espera expira,
a transferência termina sem contagem. Progresso e exportação compartilham
128 vagas de assinatura e um timeout de seis segundos. Ao esgotar as vagas,
o servidor retorna 503. O encerramento cancela as assinaturas e desfaz as pausas.

<a id="binary"></a>
## Confira o recibo binário

GET `/test/binary/receipt` retorna 200 com `application/octet-stream` e
`Content-Disposition: attachment; filename="receipt.bin"`. O byte de índice
`i` contém `i % 256` ao longo de 2.097.152 bytes gerados em blocos de 32 KiB.
`X-Receipt-SHA256` sempre identifica o recibo decodificado completo,
inclusive em respostas parciais. Seu valor é
`91d3beb88a9b2f778a6c44a1c53b63d3c79931845a9aef84b3fb414610bd1938`.

Use `Accept-Encoding: gzip` para compactar. Omitir o header ou usar
`identity` ou `gzip;q=0` seleciona a versão sem compactação com Content-Length.
Outros valores retornam 406. Alguns clientes solicitam e decodificam gzip
automaticamente. Limite a leitura antes e depois da descompactação.
`/test/binary/corrupt` força gzip sem o rodapé. Leia o decodificador até o
fim mesmo que o resumo criptográfico confira.

Um único intervalo de bytes força a versão sem compactação. Intervalos
fechados, sem fim especificado e sufixos retornam 206 com Content-Range.
O fim é inclusivo e limitado ao último byte. Intervalos inválidos,
múltiplos, impossíveis ou no perfil corrompido retornam 416 e
`Content-Range: bytes */2097152`. O gerador para ao detectar cancelamento
ou falha de escrita. Nenhum arquivo é retido.

<a id="attachments"></a>
## Confira o envio de anexos

Faça POST de `multipart/form-data` para `/payments/{id}/attachments` em um
pagamento existente. Use ao menos um `note` em UTF-8 sem nome de arquivo
(`text/plain` opcional) e um `file` com nome de arquivo não vazio e tipo
`application/octet-stream` ou `text/plain`. Arquivos vazios e nomes de campos
repetidos são válidos. Uma resposta 200 traz um array `parts` em ordem com
apenas `name`, `type`, `size` em bytes e `sha256` em minúsculas dos bytes
originais de cada parte. O tipo padrão de uma nota é `text/plain`. O
serviço nunca abre, armazena ou devolve nomes de arquivo.

```sh
curl -fsS "$base/test/binary/receipt" -H "$auth" -H "$trace" -H 'Range: bytes=0-15' | od -An -tx1
printf '\000\377' | curl -fsS "$base/payments/$id/attachments" -H "$auth" -H "$trace" \
  -F note=demo -F 'file=@-;filename=demo.bin;type=application/octet-stream'
```

Os limites são 12 partes, 64 KiB por parte e 256 KiB no total, inclusive o
envelope MIME. O servidor também conta envios de tamanho desconhecido.
Exceder o limite retorna 413. Campos inválidos ou ausentes, delimitadores
incorretos e codificações de transferência nas partes retornam 400.
Outro tipo de mídia externo retorna 415. Pagamentos desconhecidos retornam
404. O serviço mantém em memória no máximo uma parte limitada por vez.
Nunca escreve arquivos temporários, altera pagamentos ou chama dependências,
mesmo após uma desconexão.

Execute o [teste com Compose](../../scripts/smoke.py) e os
[testes de loopback](../../internal/payments) para verificar entrega e
isolamento. Registre o SHA completo do merge testado ao
[fixar a revisão](index.md#isolation).
