<a id="overview"></a>
# Verifique uma imagem do Playground

O Playground segue SemVer de forma independente do StepPort Go. Use nomes
estáveis no formato `vMAJOR.MINOR.PATCH`. Enquanto a versão principal for
zero, descreva as mudanças incompatíveis de HTTP ou configuração antes de
atualizar. Compare o [fluxo de pagamento](index.md#payment), as respostas de
erro, os mapeamentos dos mocks, as variáveis de ambiente e as
[notificações](index.md#notifications) com a revisão fixada pelo consumidor.
Registre os dois commits nas notas da versão.

<a id="build"></a>
## Teste o build de um commit

Na raiz do repositório, use Git, Python 3.12 e Docker Compose v2.
Aqui `v0.1.0` é um exemplo. O teste dispensa conta no registro e tag Git.
Para verificações offline, mantenha em cache as imagens fixadas da base Go e do
WireMock, os módulos Go locais e os módulos em cache no BuildKit para esta
revisão. Execute as verificações uma vez com acesso à rede para preencher os
caches de Go e Docker. Essas verificações dispensam PostgreSQL.

```sh
go test -race ./...
python3 -B scripts/build_image.py v0.1.0 --revision "$(git rev-parse HEAD)"
```

O [script de build](../../scripts/build_image.py) usa apenas arquivos do commit.
Ele verifica os rótulos OCI de origem, revisão e versão e confirma que o Compose
executa a mesma imagem. O [teste de fumaça](../../scripts/smoke.py) cobre
decisões, repetições, estornos, falhas e entrega de notificações. Ele remove a
própria infraestrutura. Use `python3 scripts/smoke.py` para testar alterações
locais antes do commit.

<a id="publish"></a>
## Publique após aprovação

Os checks de PR têm acesso somente de leitura. O [workflow manual Playground image](../../.github/workflows/image.yml)
roda na branch protegida `main` do repositório oficial. Para executar apenas
o build e os testes, deixe `publish` desmarcado.

Após aprovação explícita do mantenedor, confirme que os checks passaram no
commit pretendido. A tag Git estável deve apontar para esse mesmo commit da
`main`. Selecione a versão e ative `publish` apenas na execução autorizada.
Um job separado com permissão de escrita em pacotes carrega a imagem verificada
pelo ID e envia somente a nova versão para `ghcr.io/stepport/stepport-playground`.
Registre o digest do registro exibido no log do envio. O ID local da imagem
Docker identifica um objeto diferente. Nunca reutilize uma versão existente.

<a id="rollback"></a>
## Verifique ou restaure uma versão publicada

Defina `PLAYGROUND_DIGEST` com um digest registrado, incluindo `sha256:`.
Para reverter, use o último digest que funcionou e a configuração correspondente.

```sh
image="ghcr.io/stepport/stepport-playground@${PLAYGROUND_DIGEST:?Set a registry digest}"
docker pull "$image"
python3 scripts/smoke.py --image "$image"
```

Após o teste de fumaça passar, fixe essa imagem na infraestrutura consumidora,
recrie o serviço e confira a [saúde](index.md#run). O teste preserva a imagem
fornecida. Recriar o serviço descarta os pagamentos em memória.
