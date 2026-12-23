FROM rabbitmq:4.4.2-alpine@sha256:7238c0fb55d0f18f338b675113e8d09222a2bf9749cd3bccc74e88a8fae99151
COPY --chmod=0444 rabbitmq.conf /etc/rabbitmq/conf.d/30-playground.conf
COPY --chmod=0444 definitions.json /definitions.json
COPY --chmod=0555 entrypoint.sh /start-rabbitmq
COPY --chmod=0555 check-topology.sh /check-topology
RUN sed -i 's/\r$//' /start-rabbitmq /check-topology
USER rabbitmq
ENTRYPOINT ["/start-rabbitmq"]
