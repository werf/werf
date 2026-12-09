---
title: Importing from images
permalink: usage/build/stapel/imports.html
author: Alexey Igrychev <alexey.igrychev@flant.com>
directive_summary: import
---

The size of the final image can grow dramatically due to the assembly tools and source files eating up space. These files are generally not needed in the final image.
To avoid this, the Docker community suggests installing tools, building, and removing irrelevant files in one step:

```Dockerfile
RUN “download-source && cmd && cmd2 && remove-source”
```

> You can do the same in werf — just specify the relevant instructions for some _user stage_. Below is an example of specifying the _shell assembly instructions_ for the _install stage_:
```yaml
shell:
  install:
  - "download-source"
  - "cmd"
  - "cmd2"
  - "remove-source"
```

However, this method does not support caching. Thus, a build toolkit will be installed all over again.

Another way is to use a multi-stage build, a feature supported in Docker since version 17.05:

```Dockerfile
FROM node:latest AS storefront
WORKDIR /app
COPY react-app .
RUN npm install
RUN npm run build

FROM maven:latest AS appserver
WORKDIR /app
COPY . .
RUN mvn package

FROM java:8-jdk-alpine
COPY --from=storefront /app/react-app/build/ /static
COPY --from=appserver /app/target/AtSea-0.0.1-SNAPSHOT.jar /app/AtSea.jar
```

The point of this approach is to describe several auxiliary images and selectively copy artifacts from one image to another, leaving all the unnecessary data outside the final image.

werf offers the same approach.

> Why doesn't werf use multi-stage assembly?
* Historically, _imports_ came much earlier than the Docker multi-stage mechanism, and
* werf allows for greater flexibility when working with auxiliary images.

## Import configuration

Importing _resources_ from the _images_ must be described in the `import` directive in the _destination image_ in the _image_ config section. `import` is an array of records, where each record must contain the following:

- `from: <image name>`: _source image_; the name of the image copy files from. Both imports from images of the current project and from external images in the format `image_name:tag` or `image_name@digest` are supported.
- `add: <absolute path>`: _source path_; the absolute path to the file or directory in the _source image_ to copy from.
- `to: <absolute path>`: _destination path_; the absolute path in the _destination image_. If absent, the _destination path_ defaults to the  _source path_ (as specified by the `add` directive).
- `before: <install || setup>` or `after: <install || setup>`: _destination image stage_; the stage to import files. Currently, only _install_ and _setup_ stages are supported.

An example of the `import` directive:

```yaml
import:
  - from: application-assets
    add: /app/public/assets
    to: /var/www/site/assets
    after: install
  - from: node:20-alpine
    add: /usr/share/nginx/html
    to: /var/www/site/prebuilt
    after: setup
```

As with the _git mappings_ configuration, include and exclude file and directory masks are supported (`includePaths: []` and `excludePaths: []`, respectively). Masks must be specified relative to the source path (as in the `add` parameter).
You can also specify an owner and a group for the imported resources, `owner: <owner>` and `group: <group>`.
This behavior is similar to the one used when adding code from Git repositories, and you can read more about it in the [git directive section]({{ "usage/build/stapel/git.html" | true_relative_url }}).

> Note that the path of imported resources and the path specified in _git mappings_ must not overlap.

### Destination path rules

What ends up at the _destination path_ depends on whether the _source path_ is a directory or a file.

If `add` is a **directory**, its contents are merged into `to`. Files already present in `to` are kept, and files with the same name are overwritten. This is why several imports may target the same directory.

If `add` is a **file**, the outcome depends on the _destination image_:

- if `to` does not exist, the file is created at exactly that path — `add: /app/config.yaml` with `to: /etc/app.yaml` produces `/etc/app.yaml`;
- if `to` already exists as a directory, the file is placed inside it — the same import with `to: /etc` produces `/etc/config.yaml`.

werf creates only the parent directory of `to`, so whether `to` itself exists is decided by the _destination image_ — pin the full file path when the difference matters.

A trailing slash in `to` (anything other than `to: /`) is a configuration error and fails the build: write `to: /usr/sbin`, not `to: /usr/sbin/`.

### Importing from another platform

By default, each platform of a multi-platform image imports from the same platform of the _source image_. The `platform` parameter selects one platform of the _source image_ for all platforms of the _destination image_. In `add` and `to`, `${TARGETOS}`, `${TARGETARCH}`, `${TARGETVARIANT}` and `${TARGETPLATFORM}` are replaced with the platform of the _destination image_, so each platform picks its own file:

```yaml
image: opentofu
from: golang:1.25
platform: [linux/amd64]
shell:
  install:
  - for p in linux/amd64 linux/arm64 darwin/arm64; do GOOS=${p%/*} GOARCH=${p#*/} go build -o /out/tofu-${p%/*}-${p#*/} ./cmd/tofu; done
---
image: base-opentofu
from: scratch
platform: [linux/amd64, linux/arm64, darwin/arm64]
import:
- from: opentofu
  platform: linux/amd64
  add: /out/tofu-${TARGETOS}-${TARGETARCH}
  to: /opentofu
  before: setup
```

werf publishes `base-opentofu` as one manifest list with all three platforms.

An image for a non-linux platform, such as `darwin/arm64`, cannot run build containers. It must be built `from: scratch` without `shell` instructions: werf assembles it from imports and git on the platform of the build host and labels the result with the target platform. Such an image requires `--repo`, and other images cannot import from it.
