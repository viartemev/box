# Claude Code в песочнице box. Авторизация — заглушка в CLAUDE_CODE_OAUTH_TOKEN
# (токен подписки из `claude setup-token`); настоящий токен подставляет box на выходе.
ARG BASE=box-base:latest
FROM ${BASE}

# Версия закреплена: новая ставится правкой здесь и `box images build`, а не сама собой.
ARG CLAUDE_CODE_VERSION=2.1.326
# Без --ignore-scripts: postinstall (install.cjs) ставит нативный бинарник claude из пакета
# платформы; без него команды claude нет. Других зависимостей у пакета нет.
RUN npm install -g --no-fund --no-audit "@anthropic-ai/claude-code@${CLAUDE_CODE_VERSION}" \
 && npm cache clean --force

# Без онбординга и подтверждения режима без запросов: границы задаёт песочница, а не агент.
COPY --chown=agent:agent claude.json /home/agent/.claude.json
COPY --chown=agent:agent settings.json /home/agent/.claude/settings.json

ENV DISABLE_AUTOUPDATER=1 \
    DISABLE_TELEMETRY=1 \
    DISABLE_ERROR_REPORTING=1 \
    CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC=1
