# SPDX-FileCopyrightText: © 2025 DSLab - Fondazione Bruno Kessler
#
# SPDX-License-Identifier: Apache-2.0

# The two images of the sidecar test, from binaries that run.sh has built.
# Neither is published.

# The gateway as the layer image has it: a static binary at /opt/dh/bin and
# nothing else. The layer image itself (Dockerfile.layer) runs the same way.
FROM scratch AS gateway
COPY dhgateway /opt/dh/bin/dhgateway
ENTRYPOINT ["/opt/dh/bin/dhgateway"]
CMD ["run"]

# The workload: a server of the OpenAI APIs that knows nothing of the gateway.
FROM scratch AS engine
COPY mock /mock
ENTRYPOINT ["/mock"]
