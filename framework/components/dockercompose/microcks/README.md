# Microcks

[Microcks](https://github.com/microcks/microcks) is a generalized mocking framework for unified mock representation against different protocols. The framework allows to run multiple mocks on a single image, and easily onboard new mocks through API spec definitions and lightweight yaml metadata.

The reason for the usage of the framework is to simplify building and maintaining mocks - the library handles request / response matching, custom dispatching logic (e.g. when responses have to be dynamic based on request adjustment), and allows to focus on defining testing behaviours quickly rather than requiring to boilerplate new mock services each time a new use-case arises.

## Usage

1. Define your `api-specs`, as in the [API Spec Files](#api-spec-files) section. An example of files that should be contained in this folder live within [examples](./examples).

2. Define an override in your repo - `compose/microcks.override.yaml`

```yml
services:
  microcks:
    # Define custom profiles when to run microcks
    profiles:
      - mock-api

  microcks-provisioning:
    profiles:
      - mock-api
    # Inject API specs that should be ran in microcks
    volumes:
      - ${PWD}/api-specs:/api-specs:ro
```

3. Include it in your compose file:

```sh
include:
  - path:
      - https://github.com/smartcontractkit/chainlink-testing-framework.git#main:framework/components/dockercompose/microcks/docker-compose.yaml
      - compose/microcks.override.yaml
```

4. `docker compose` will now start up microcks and provision the resources from your specs

## API Spec Files

* [API Specs](https://microcks.io/documentation/references/artifacts/) are primary artifacts loaded with the `:true` flag. Microcks supports a wide variety of specs (GraphQL, OpenAPI, protobuf, etc.) that can be imported directly to define mock APIs. Example: [examples/api.json](./examples/api.json)

* [APIExamples](https://microcks.io/documentation/references/examples/) yaml files can be used to define request and response examples for the mock. You can define multiple examplse per endpoint. Example: [examples/api-examples.yaml](./examples/api-examples.yaml)

* [APIMetadata](https://microcks.io/documentation/references/metadata/) yaml files can be used to define response behaviour, for more complex request matching. For example - microcks, by default, matches HTTP requests based on its path params. The metadata allows overriding this behaviour to match on body contents, or dynamically using a script dispatcher. Example: [examples/api-metadata.yaml](./examples/api-metadata.yaml)

* `artifacts.txt` - mandatory file, to define file names to import into microcks. Each entry is separated by a newline, and is in format `<filename>:<boolean>`. The boolean defines whether this is an API definiton (`true`), versus API metadata/examples (`false`). Example: [examples/artifacts.txt](./examples/api-metadata.yaml)
