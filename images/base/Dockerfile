# Базовый образ песочницы box: git, glab, Go, make, gcc, python3, Docker (только для --docker), пользователь agent.
# Агентские образы (claude, codex, pi) строятся поверх.
# Образы закреплены по digest: тег может начать указывать на другое содержимое, digest — нет.
# Обновление: docker pull <тег> && docker inspect --format '{{index .RepoDigests 0}}' <тег>
FROM docker:29-dind@sha256:4bbc7223f81db790097c6dea42fb93e05b8fead4f0431fbe6ccaba6e8473201c AS docker
# glab 1.131.0
FROM gitlab/glab@sha256:fc499cf163a192f07b46f8ac1d40fbda6a0abea592a9a3d5cdcd2210317a1799 AS glab
# Та же версия Go, что в CI box. Модули — через GOPROXY, который задаёт box (go в box.yaml).
# golang 1.26.11-bookworm
FROM golang@sha256:dc40a13b61304647ed7e5d581d246b86413dfc29d63c6d018310feb93cd98fc0 AS go

FROM node:22-bookworm-slim@sha256:e9f565d32859f0cbfb52125eafe8be39390f24dac302dc3cdf566e8ba3ab21ee

# Сборка: агент не может доустановить пакеты (нет root и сети к apt), поэтому
# make, C/C++ (cgo, go test -race), python3 с venv и архиваторы — сразу в образе.
# libc6-dev ставим явно: gcc лишь рекомендует его, а без заголовков cgo не соберётся.
RUN apt-get update \
 && apt-get install -y --no-install-recommends \
      ca-certificates curl git jq less procps ripgrep iptables util-linux \
      make gcc g++ libc6-dev python3 python3-venv unzip zip xz-utils patch file \
 && rm -rf /var/lib/apt/lists/*

# Статические бинарники Docker — dockerd запускается только в сессиях с --docker.
COPY --from=docker /usr/local/bin/ /usr/local/bin/
COPY --from=docker /usr/local/libexec/docker/cli-plugins/ /usr/local/libexec/docker/cli-plugins/
COPY --from=glab /usr/bin/glab /usr/local/bin/glab
COPY --from=go /usr/local/go /usr/local/go

# Пользователь agent с uid 1000: box монтирует рабочую копию как принадлежащую ему.
# В node-образе uid 1000 уже занят пользователем node — переименовываем его.
RUN usermod -l agent -d /home/agent -m node && groupmod -n agent node \
 && groupadd -f docker && usermod -aG docker agent

# В git эти файлы без бита исполнения: права задаёт сама сборка.
COPY --chmod=0755 git-credential-box box-entry box-task box-progress /usr/local/bin/
COPY box-task-lib.sh /usr/local/lib/box/task-lib.sh
COPY gitconfig /etc/gitconfig
# box-entry запускает хуки по имени. История агента и личный слой — первыми (00-, 01-):
# box-files, box-services и остальные пишут поверх слоя, а не слой поверх них.
COPY box-state.sh /etc/box/entry.d/00-box-state.sh
COPY box-home.sh /etc/box/entry.d/01-box-home.sh
COPY git-https.sh /etc/box/entry.d/git-https.sh
COPY box-services.sh /etc/box/entry.d/box-services.sh
COPY box-files.sh /etc/box/entry.d/box-files.sh
COPY box-mcp.sh /etc/box/entry.d/box-mcp.sh
COPY --chown=agent:agent glab-config.yml /home/agent/.config/glab-cli/config.yml
RUN chmod 0600 /home/agent/.config/glab-cli/config.yml

# PATH задаётся один раз: в одной инструкции ENV каждое $PATH берёт значение до неё,
# и второе присваивание стирало первое — инструменты box пропадали из PATH.
# /opt/box/tools/bin — инструменты box (box tools add), папка хоста только на чтение, см. sandbox.GuestTools.
ENV PATH=/opt/box/tools/bin:/home/agent/go/bin:/usr/local/go/bin:$PATH \
    GLAB_CHECK_UPDATE=false \
    GLAB_SEND_TELEMETRY=false \
    DO_NOT_TRACK=1 \
    GOPATH=/home/agent/go

WORKDIR /home/agent
ENTRYPOINT ["/usr/local/bin/box-entry"]
CMD ["bash"]
