FROM manimcommunity/manim

USER root

RUN apt-get update && \
    apt-get install -y --no-install-recommends \
        fonts-noto-cjk \
        fontconfig && \
    fc-cache -fv && \
    rm -rf /var/lib/apt/lists/*

USER manimuser

WORKDIR /manim

COPY --chown=manimuser:manimuser manim_probe.py /opt/agent-manim/manim_probe.py