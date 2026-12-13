<a id="overview"></a>
# StepPort Playground

O Playground será um serviço em Go para testar fluxos de pagamento via HTTP.
Ele manterá os dados em memória e chamará serviços simulados de clientes,
banco e notificações. Terá testes e versões próprios, sem depender do StepPort.

<a id="boundary"></a>
## Decida onde adicionar um teste

O teste que verifica se a ausência do cliente impede uma chamada ao banco
fica aqui, junto ao serviço. O teste que verifica se um step Gherkin detecta
a ausência dessa chamada fica no
[StepPort Go](https://github.com/stepport/stepport-go), que usará uma revisão
específica do Playground. Combine o comportamento HTTP observável nas
[issues do GitHub](https://github.com/stepport/stepport-playground/issues)
antes de alterar esse contrato.

<a id="checks"></a>
## Verifique uma contribuição

Ainda não há servidor para executar nem imagem para baixar. Com Git e Python
3.12, execute estas verificações na raiz do repositório após adicionar os
novos arquivos à área de preparação do Git. Atualize `origin/main` antes de começar.

```sh
python3 -B -m unittest discover -s scripts -p 'test_*.py'
python3 scripts/check_docs.py --base origin/main
```

Siga o [guia de contribuição](../../CONTRIBUTING.md) e confira se as duas
traduções têm o mesmo sentido antes de enviar um pull request.
