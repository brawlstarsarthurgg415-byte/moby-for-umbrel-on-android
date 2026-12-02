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
| `cmd/termux-compose` | CLI: `config`, `config --format json`, `config --images`, `check`, `pull`, `up`, `logs`, `rm`, `down`, `ps`, `vm-lab` |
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

### VM LAB COMPARTILHADA (implementação experimental)
- Apps cujo Compose contém somente serviços NATIVE são executados por PRoot no Termux. Se qualquer serviço exigir ADAPT ou EMULATE, **o projeto Compose inteiro** é encaminhado para a Debian 13 ARM64 persistente na VM-Lab. Isso preserva a rede e as dependências entre os serviços, mas ainda não separa automaticamente os serviços nativos e os convidados de um mesmo Compose; essa divisão por serviço precisa de uma ponte de rede e descoberta entre os dois runtimes.
- A VM instala Docker Engine e Docker Compose v2; a execução remota usa SSH local com chave dedicada. Disco, PID, hora de início e encaminhamentos de porta são persistidos, permitindo reutilizar a VM entre chamadas do CLI.
- A VM recebe apenas o diretório `UMBREL_DATA_DIR` (por padrão `~/umbrel-data`), nunca todo o `$HOME`. O caminho é validado após resolver symlinks. Arquivos Compose e bind mounts fora desse diretório são recusados. O entrypoint do Tor e os fragmentos comuns do Umbrel são copiados para essa área compartilhada.
- O comando `termux-compose vm-lab status|start|stop` permite verificar e controlar a VM compartilhada. Parar um projeto com `down` não desliga a VM, pois outros apps podem usá-la.
- O guest cria a rede externa `umbrel_main_network` esperada pelos Compose do Umbrel. Para apps com `app_proxy`, o adapter encontra o container indicado por `APP_HOST`, inicia um proxy TCP dentro da Debian guest com `socat` e encaminha uma porta de loopback Android via QEMU. O gateway e os widgets do Umbrel usam esse endereço local, não o IP privado da rede Docker guest.
- O encaminhamento implementado nesta versão cobre portas TCP fixas 1024-65535. UDP, intervalos, portas automáticas e bind mounts externos ainda são recusados. A VM instala `socat`; o Termux host precisa do pacote `openssh` para controlar o guest.

### AINDA NÃO VALIDADO
- Primeiro boot Debian, instalação do Docker e do QEMU binfmt no S23+; ainda depende de teste real no telefone.
- Nem todo requisito de host é reproduzível dentro da VM: dispositivos Android/USB, modo de rede host, GPU e permissões específicas continuam incompatíveis. O Tor do guest usa o gateway QEMU `10.0.2.2` para alcançar o host; a acessibilidade do listener do app gateway nessa rota ainda precisa ser validada no S23+.
- Ainda não há divisão automática por serviço dentro de um único Compose: apps mistos rodam inteiros na VM-Lab se ao menos um serviço exigir esse runtime. Componentes nativos declarados em `runtimeComponents` seguem o supervisor por componente.
- Verificar que todos os comandos usados pelo script legado do Umbrel foram cobertos (`config --format json`, `pull`, `up`, `logs`, `rm`, `down`). `docker inspect`, API Docker completa, builds de imagens e outras chamadas fora do subconjunto ainda podem falhar.
- O catálogo não pode ser marcado como totalmente compatível até que cada app seja testado. CI não substitui o primeiro boot no aparelho.
