<a id="overview"></a>
# Verifique os efeitos de um pagamento

Execute as [verificações atuais](#baseline) para comparar as respostas HTTP
com observações independentes em cada banco de dados. O [cache de relatórios](#reports)
e o [histórico de pagamentos com decisões distintas](#decisions) descrevem
verificações propostas na [issue #55](https://github.com/stepport/stepport-playground/issues/55).
O serviço ainda mantém os relatórios em memória.

<a id="baseline"></a>
## Execute as verificações atuais separadamente

Na raiz do repositório, use Go 1.26, Python 3.12 e Docker Compose v2
com `--wait`. Execute um comando por vez.

```sh
go test -count=1 -run '^TestRedisConfiguration$' ./cmd/playground
python3 -B scripts/smoke.py
python3 -B scripts/postgresql.py
python3 -B scripts/redis_replay.py
```

O [teste de configuração](../../cmd/playground/main_test.go) verifica se a
ativação simultânea do PostgreSQL e do Redis impede a inicialização. O
[teste de fumaça](../../scripts/smoke.py) usa o armazenamento padrão em
memória. Ele verifica a repetição e um relatório com três pagamentos.
Cada script Python cria seu próprio projeto Compose com portas temporárias
e remove os recursos ao sair. Use dados sintéticos, mantenha as credenciais
fora dos logs e repita o teste com um novo projeto.

Cada script de persistência cria um pagamento de 1250 centavos em BRL e
repete o mesmo `POST /payments` na mesma instância com a chave de idempotência
original e um novo ID de correlação. Espere duas respostas 201 com o mesmo
ID de pagamento, corpo e `Location`. Cada uma devolve o próprio ID de
correlação. Confira nos históricos do WireMock se houve uma única consulta
ao cliente e uma única autorização no banco para o par de requisições.
Ao fim dos demais casos, cada script espera um total de quatro consultas ao
cliente e quatro chamadas ao banco. A execução do PostgreSQL também exige
duas notificações.

| Verificação independente | Evidência após a criação e a repetição |
|---|---|
| [PostgreSQL](../../scripts/postgresql.py) | Consulte todas as criações do cliente de teste como `payment_reader`. Ambas as leituras retornam exatamente uma linha com o ID original, o UUID do cliente, `1250`, `BRL` e `AUTHORIZED`. |
| [Redis](../../scripts/redis_replay.py) | Leia a [chave exata da repetição](redis.md#lifecycle) no primário. A criação, a repetição e um conflito de chave preservam o UUID original do pagamento e o mesmo instante de expiração. Após forçar a expiração, a repetição ainda retorna esse pagamento sem recriar a chave. |

Os scripts verificam os valores internamente. Para vê-los, use os exemplos
independentes do [PostgreSQL](postgresql.md#replay) e do [Redis](redis.md#replay).
Registre o ID de cada execução. No Redis, obtenha a hora do servidor antes
do primeiro POST e novamente junto com a leitura. Em milissegundos Unix,
o `PEXPIRETIME` inicial deve estar entre essas duas medições acrescidas de
60.000 ms, incluindo os limites, e ainda no futuro. Nas repetições,
compare os instantes absolutos de expiração.

<a id="reports"></a>
## Proposta de cache Redis para relatórios concluídos

Use um perfil opcional separado com um novo UUID por execução e contas
dedicadas de leitura e escrita restritas às chaves de relatórios daquela
execução. Preserve o [contrato HTTP de relatórios](semantics.md#reports) e
o registro de pagamento de 60 segundos. A validade do cache é configurável
em segundos inteiros positivos. O exemplo usa 120 segundos a partir da
gravação no Redis, independentemente da validade do recurso de status HTTP.

1. Comece com exatamente dois pagamentos em memória. Envie um único
   `POST /reports?mode=hold` vazio. Salve o campo `id` do corpo da resposta
   202 como `reportId` opaco. Confira se o `Location` relativo é `/reports/<reportId>`.
   Use o ID sem alterações em `playground:<runId>:reports:<reportId>`.
2. Confirme `PENDING` e a ausência da chave. Adicione um terceiro pagamento
   e libere a mesma tarefa uma vez com um PUT vazio antes do prazo de seis
   segundos. O 204 confirma a liberação. Consulte apenas a URL original com
   GET, com um prazo final. Antes de expor `COMPLETED`, a tarefa deve
   confirmar uma única gravação atômica da string JSON e de sua expiração.
3. Leia a chave exata e compare o valor decodificado e o resultado HTTP com
   o objeto esperado abaixo, substituindo o ID pelo da tarefa enviada. A
   contagem corresponde aos dois pagamentos presentes no momento da submissão.

```json
{"id":"<reportId>","status":"COMPLETED","count":2}
```

Verifique a expiração inicial com a hora do Redis logo antes da liberação e
na primeira leitura, usando 120.000 ms. Novos GETs e um segundo PUT (409)
devem preservar o valor, a expiração e a contagem de chamadas ao banco.
Um novo relatório deve contar três pagamentos. Confira as tentativas de
gravação de forma independente nos testes do serviço.

| Caso | Observação exigida |
|---|---|
| Tarefa retida, `mode=fail`, prazo de liberação esgotado ou encerramento antes do envio da gravação | Nenhuma gravação. A tarefa com falha ou prazo esgotado chega a `FAILED`. O encerramento descarta a tarefa. Apenas interromper a consulta mantém a tarefa ativa. |
| Rejeição confirmada da gravação | A tarefa chega a `FAILED` sem novo resultado. Preserve qualquer valor preexistente. |
| Perda da confirmação ou cancelamento após o envio da gravação | Não sinalize sucesso nem repita a gravação. A tarefa chega a `FAILED` se ainda estiver disponível. Pode haver zero ou um resultado. Considere a verificação falha e inspecione a chave exata antes de remover o ambiente. |

Uma leitura negada, incompleta ou com prazo esgotado não comprova ausência.
Confirme que um registro alheio ao teste permaneceu intacto e remova apenas
os recursos do projeto descartável.

<a id="decisions"></a>
## Proposta de verificação de duas decisões no PostgreSQL

O script atual verifica uma recusa para outro cliente. Para conferir as
duas decisões de um mesmo cliente, inicie um novo projeto com o
[exemplo do PostgreSQL](postgresql.md#replay). Substitua o laço de repetição
pela sequência abaixo. Use o [cliente de exemplo](index.md#payment) com os
mapeamentos incluídos ou registre respostas equivalentes do serviço de
clientes e do banco para um novo UUID. Mantenha BRL, gere chaves distintas
A e B e altere o ID de correlação a cada POST.

| Ação | Resultado HTTP esperado | Linhas deste cliente | Consultas ao cliente / chamadas ao banco acumuladas |
|---|---|---|---|
| Inicie e envie 0 com A | 400 `INVALID_AMOUNT` | Nenhuma antes ou depois | 0 / 0 |
| Envie 1250 com A | 201 `AUTHORIZED` | Primeiro ID, 1250, autorizado | 1 / 1 |
| Envie 9999 com B | 201 `DECLINED` | Primeira linha e outro ID, 9999, recusado | 2 / 2 |
| Repita 1250 com A | Corpo e `Location` originais do 201 | Mesmas duas linhas | 2 / 2 |
| Envie 9999 com A | 409 `IDEMPOTENCY_CONFLICT` | Mesmas duas linhas | 2 / 2 |

Após cada ação, leia os cinco campos da criação filtrando apenas pelo cliente.
Use `ORDER BY amount, id` para comparar posições. Filtrar pelos IDs retornados
ou limitar o número de linhas pode ocultar uma duplicata. Verifique os
históricos completos do serviço de clientes e do banco e preserve uma linha
de outro cliente.

Uma recusa é uma decisão registrada. Uma [falha de gravação](postgresql.md#failures)
após a chamada ao banco retorna 503 `PAYMENT_STORAGE_UNAVAILABLE`. Um
rollback confirmado não acrescenta linha. Se a confirmação do commit se
perder, pode haver zero ou uma nova linha. Considere a verificação falha e
inspecione a base isolada antes de remover o ambiente.
