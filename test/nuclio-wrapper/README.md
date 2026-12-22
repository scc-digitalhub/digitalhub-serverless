# nuclio Python wrapper

The process the processor starts to run Python handlers, shared by every local test: each
`run.sh`, `test/openinference/integration` and `integration_tests` point
`NUCLIO_PYTHON_WRAPPER_PATH` at `_nuclio_wrapper.py` here. It imports `wrapper_common.py`,
which must stay next to it.

Both files are those of the image the Python runtime images are built from
(`NUCLIO_LABEL` in `Dockerfile.handler` and `Dockerfile.layer`), so local tests run what is
shipped: `quay.io/nuclio/handler-builder-python-onbuild:1.14.2`. They need the
`nuclio-sdk` version that image installs, `0.5.15`.

The image's files differ from those of the nuclio Go module at the same version: take them
from the image. To update them after changing `NUCLIO_LABEL`:

```bash
image=quay.io/nuclio/handler-builder-python-onbuild:<version>-arm64
container=$(docker create --platform linux/arm64 "$image")
docker export "$container" | tar -x -C /tmp home/nuclio/bin/py/_nuclio_wrapper.py \
  home/nuclio/bin/py/wrapper_common.py home/nuclio/bin/py/requirements/common.txt
docker rm "$container"
cp /tmp/home/nuclio/bin/py/_nuclio_wrapper.py /tmp/home/nuclio/bin/py/wrapper_common.py test/nuclio-wrapper/
cat /tmp/home/nuclio/bin/py/requirements/common.txt   # the nuclio-sdk version to use in tests
```
