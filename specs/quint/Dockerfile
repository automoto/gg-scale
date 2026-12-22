# Runs check.sh on a computer that has no Node.js and no Java: `make quint-docker`.
# The Apalache distribution that Quint downloads (it contains TLC) needs Java 21.
FROM eclipse-temurin:21-jre@sha256:29a28010cbba870b62ada5c495c258393aef8476c9ba886059de4901024bbd6b AS jre

FROM node:22-bookworm-slim@sha256:c88745c2d38bc82ba20d2bdfdb18423b1d2b8968dbcfc6dbae140044ed14b31e
COPY --from=jre /opt/java/openjdk /opt/java/openjdk
ENV JAVA_HOME=/opt/java/openjdk
ENV PATH="/opt/java/openjdk/bin:${PATH}"
RUN npm install -g @informalsystems/quint@0.35.0
WORKDIR /work
