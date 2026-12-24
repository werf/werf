---
title: Base image
permalink: usage/build/stapel/base.html
author: Alexey Igrychev <alexey.igrychev@flant.com>
directive_summary: base_image
---

Here's a minimal `werf.yaml`. It describes an _image_ named `example` that is based on a _base image_ named `alpine:latest`:

```yaml
project: my-project
configVersion: 1
---
image: example
from: alpine:latest
```

A _base image_ can be declared with the `from` directive.

## from

The `from` directive specifies the base image: another image defined in `werf.yaml` (e.g. `backend`) or an external image with a tag or digest (e.g. `nginx:1.25`, `nginx@sha256:4c08b11ec901041edf324726b611fe88ed78a10a24710400980167d549597ffc`).

### Using external images

When using an external image, a tag or digest is required:

```yaml
from: <image>:<tag>
```

```yaml
from: <image>@<digest>
```

By default, the assembly process does not depend on the actual _base image_ digest in the repository, it only depends on the value of the _from_ directive.
Thus, changing the _base image_ locally or in the repository will not affect the build as long as the _from_ stage exists in the _storage_.

Use the _fromLatest_ directive to ensure that the current _base image_ is used. If this directive is set, werf will check for the current digest of the base image in the container registry at each run.

Here is an example of how to use the fromLatest directive:

```yaml
fromLatest: true
```

> By default, giterminism does not allow the use of the `fromLatest` directive (you can read more about it [here]({{"usage/project_configuration/giterminism.html" | true_relative_url }}))

### Using images from current project

In addition to the image from the repository, the _base image_ can also refer to an _image_ defined in the same `werf.yaml`.

```yaml
from: <image name>
```

If the _base image_ is specific to a particular application,
it makes sense to store its description together with _images_ which use it as opposed to storing the _base image_ in a container registry.

This method comes in handy if the stages of the existing _stage conveyor_ are not enough for building the image. Using the image described in the same `werf.yaml` as the base image, you can essentially build your own _stage conveyor_.

<a class="google-drawings" href="{{ "images/configuration/base_image2.svg" | true_relative_url }}" data-featherlight="image">
    <img src="{{ "images/configuration/base_image2.svg" | true_relative_url }}" alt="Conveyor with from stages">
</a>

## fromCacheVersion

As described above, normally the build process actively uses caching. During the build, a werf checks to see if the base image has changed. Depending on the directives used, the digest or the image name and tag are checked for changes. If the image is unchanged, the digest of the from stage is unchanged as well. If there is an image with this digest in the stages storage, it will be used during the build.

You can use the `fromCacheVersion` directive to manipulate the digest of the `from` stage (since the `fromCacheVersion` value is part of the stage digest) and thus force the rebuild of the image. If you modify the value specified in the `fromCacheVersion` directive, then regardless of whether the _base_ image (or its digest) is changed or stays the same, the digest of the `from` stage (as well as all subsequent stages) will change. This will result in rebuilding all the stages.

```yaml
fromCacheVersion: <arbitrary string>
```

## How the Stapel builder processes CMD and ENTRYPOINT

To build a stage, werf runs a container with the `CMD` and `ENTRYPOINT` service parameters and then substitutes them with the values of the [base image]({{"usage/build/stapel/base.html" | true_relative_url }}). If these values are not set in the base image, werf resets them as follows:

- `[]` for `CMD`;
- `[""]` for `ENTRYPOINT`.

On top of that, werf resets `CMD` of the base image if `imageSpec.config.entrypoint` is specified without `imageSpec.config.cmd` (see [Working with CMD and ENTRYPOINT]({{ "usage/build/images.html#working-with-cmd-and-entrypoint" | true_relative_url }})).

Otherwise, the behavior of werf is similar to that of [Docker](https://docs.docker.com/engine/reference/builder/#understand-how-cmd-and-entrypoint-interact).
