# termux-compose — Docker Compose mínimo para Android/Termux (sem root)

Objetivo: rodar apps do Umbrel sem alterar o código do Umbrel, trocando só o
`docker compose` por este programa. Execução por **PRoot**: troca o diretório
raiz, mas **não isola** processos, rede nem memória.

## Peças
| Pacote | Função |
|---|---|
| `oci` (já existia) | baixa imagens, confere hash, extrai camadas com proteção contra path traversal |
| `compose` | lê `docker-compose.yml`, mescla vários `-f`, ordena dependências, classifica cada serviço (NATIVE / ADAPT / EMULATE), gera o YAML de `config` |
| `runner` | camadas → rootfs; monta a linha do PRoot (volumes, env, entrypoint, fake root, qemu-user para x86); detecta flags do PRoot instalado |
| `svc` | supervisor: inicia em ordem, para em ordem inversa, reinicia por política, logs por serviço |
| `cmd/termux-compose` | CLI: `config`, `config --images`, `check`, `up`, `down`, `ps` (aceita flags antes do subcomando, como o `docker compose`) |
| `images` | lista de imagens baixadas (nome, ID, digest), compartilhada por compose e pela API |
| `state` | contrato em arquivos: quais "containers" existem e como estão (escrito pelo compose, lido pela API) |
| `dockerapi` + `cmd/termux-dockerd` | API compatível com o Docker num socket Unix: `_ping`, `version`, `info`, listar/inspecionar containers (filtro por label), listar/inspecionar/remover imagens, `pull` |
| `scripts/docker` | `docker compose ...`, `docker pull`, `docker info` mapeados para as peças acima |

## Instalar e rodar no Termux (comandos curtos)
```
sh platforms/android-termux/scripts/install.sh
sh platforms/android-termux/scripts/demo.sh
```
Parar: `termux-compose down -p NOME`. Estado em `~/.termux-engine`.

## Como cada serviço é tratado
- **NATIVE**: roda por PRoot como está.
- **ADAPT**: roda com ajustes e avisos (`cap_add` ignorado, `network_mode: host` = rede do celular, porta < 1024 avisada, chaves de compose não implementadas listadas).
- **EMULATE**: precisa de kernel real (`privileged`, `devices`, `docker.sock`) ou de x86. x86 roda por `qemu-user` se existir `qemu-x86_64`. O resto é **recusado com mensagem** (`SKIP ... NOT SUPPORTED YET`); a camada de VM (QEMU + Docker real) **ainda não existe**.

## Relatório de compatibilidade

### PASSOU (Linux x86_64, `go test -race`; NÃO é teste no Android)
- compose: interpolação `${V:-x}`, ordem por dependência, ciclo e dependência inexistente dão erro, mesclagem de arquivos, `app_proxy` só-configuração, YAML de `config`, classificação em camadas, 8 composes reais de teste do Umbrel.
- svc: iniciar/parar, logs, reinício `on-failure`, sem reinício com `no`, SIGKILL em processo teimoso, parada em ordem inversa, comando inválido.
- runner: volumes (nomeados e absolutos), entrypoint/cmd, env, linha do PRoot, **ponta a ponta com PRoot real** (camada → rootfs → PRoot → supervisor → volume persistido + env + log).
- termux-compose: `check`, `config` e `config --images` com flags estilo docker, `up` com serviço real, `ps`, `down`, serviço `privileged` recusado.
- oci, engine, compat (já existiam): testes unitários passam.
- Compilação `android/arm64` e `linux/arm64` dos 4 binários.

### FALHOU durante o desenvolvimento (e foi corrigido)
- PRoot 5.1.0 não conhece `--kill-on-exit`/`--link2symlink` → agora detectado em tempo de execução.
- `engine.Get` devolvia ponteiro interno (race de dados) → agora devolve cópia.
- `down` esperava processo zumbi → agora zumbi conta como parado.

### NÃO SUPORTADO PELO ANDROID (sem root)
- Isolamento real (namespaces, cgroups), limites de CPU/memória, rede isolada entre apps.
- Mapear porta do host diferente da do app (PRoot compartilha a rede): `8080:80` não vira nada; o app escuta onde estiver configurado. Portas < 1024 não abrem.
- Volume somente-leitura (`:ro`) **não é imposto** (o PRoot não tem bind ro).

### NÃO TESTADO NO DISPOSITIVO REAL (S23+)
- Tudo acima rodando no Termux. Riscos conhecidos: resolução de DNS de binário Go no Android; versão do PRoot do Termux; encerramento de processos em segundo plano pelo Android; pull real do Docker Hub (sem acesso de registry no ambiente de desenvolvimento — só testado contra registry falso).
- Rodar o `umbreld` (Node) e instalar apps da loja do Umbrel.

### Camada de API do Docker (nova)
Uso: `termux-dockerd &` e `export DOCKER_HOST=unix://$HOME/.termux-engine/docker.sock`.
- **PASSOU (Linux):** testes unitários da API e um teste com o **dockerode real** (a biblioteca que o Umbrel usa) contra o socket: ping, listar containers com filtro de label, ler o IP em `umbrel_main_network`, `getImage().inspect()`, 404 para imagem inexistente (o que o Umbrel usa para decidir), 409 para remover imagem em uso, remover imagem sem uso, `pull` de imagem já presente (sem eventos de camada), `pull` que falha (erro HTTP).
- **Decisões importantes:** o "IP do container" é sempre `127.0.0.1` (PRoot usa a rede do celular). Nomes de serviços entre si resolvem por um `/etc/hosts` gerado (o Docker tem DNS interno; aqui não). Um `pull` que falha antes de baixar responde **erro HTTP**, porque o `followProgress` do dockerode não rejeita linhas de erro dentro de um stream 200. Os eventos de progresso do pull são enviados **depois** do download, sem contagem de bytes ao vivo.
- **Não suportado (responde 501):** criar/iniciar/parar containers pela API, `exec`, `logs`, redes, volumes. O Umbrel inicia e para apps pelo `docker compose` (termux-compose), não por essa API.

### Camadas NATIVE / ADAPT / EMULATE, estado real
- NATIVE e ADAPT: funcionam (PRoot) e estão testados no Linux.
- EMULATE x86: usa `qemu-user` se o pacote existir no Termux (`qemu-x86_64`); **não testado**.
- EMULATE com kernel real (`privileged`, dispositivos, `docker.sock`): **a VM (QEMU + Docker de verdade) NÃO foi implementada.** Esses serviços são recusados com mensagem. Não dá para testar uma VM Linux aqui (sem acesso ao download da imagem) e, no Android sem KVM, ela seria muito lenta.
- Apps mistos (uma parte nativa e outra na VM) exigiriam rede entre os dois mundos: não existe ainda.

### Limitações que continuam
- Todos os serviços dividem a rede do celular: dois serviços que usem a mesma porta (ex.: dois bancos na 5432) entram em conflito. Porta `8080:80` não é remapeada; portas abaixo de 1024 não abrem.
- A imagem é desempacotada uma vez por imagem e compartilhada (o app só deve escrever nos volumes).
- Sem isolamento, sem limites de CPU/memória, `:ro` não é imposto.

### NÃO TESTADO NO DISPOSITIVO REAL
Tudo. Incluindo: DNS de binário Go no Android, versão do PRoot do Termux, imagens reais do Docker Hub (sem acesso ao registry no ambiente de desenvolvimento), o `umbreld` falando com o socket, e instalar apps da loja do Umbrel.

### PRÓXIMOS PASSOS
1. Iniciar `termux-dockerd` junto com o Umbrel e definir `DOCKER_HOST` no `install-and-start.sh`.
2. Testar no S23+ com um app simples da loja do Umbrel (um que use imagem ARM64 e porta alta).
3. Camada de VM para os serviços EMULATE.
4. `depends_on: condition`, `healthcheck`, encaminhador TCP para portas.
