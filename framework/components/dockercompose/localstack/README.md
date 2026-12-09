# Localstack

[Localstack](https://github.com/localstack/localstack) provides a local AWS Cloud stack, allowing to deploy localized versions of AWS services for more accurate & lightweight integration testing.

## Usage

1. Define your templates, as defined in the [Templates](#templates) section.

2. Define an override in your repo - `localstack.override.yaml`. Templates must be placed in `/etc/localstack/init/templates`.

```yml
services:
  localstack:
    # Define custom profiles when to run localstack
    profiles:
      - localstack
    volumes:
      - ${PWD}/templates:/etc/localstack/init/templates:ro
    environment:
      # Define which services to use
      SERVICES: sqs,cloudformation
      AWS_DEFAULT_REGION: us-west-2
```

3. Include it in your compose file:

```sh
include:
  - path:
      - https://github.com/smartcontractkit/chainlink-testing-framework.git#main:framework/components/dockercompose/localstack/docker-compose.yaml
      - localstack.override.yaml
```

4. Localstack will run [initialization hooks](https://docs.localstack.cloud/aws/customization/advanced/initialization-hooks/) that are placed in `/etc/localstack/init/ready.d/` on the docker volume, in alphabetical order. Custom scripts can be added through volume overrides.

## Templates

Templates follow [Cloudformation Template](https://aws.amazon.com/cloudformation/resources/templates/) format. An example template that setups an SQS queue and a DLQ attached to it:

```yaml
AWSTemplateFormatVersion: "2010-09-09"
Resources:
  Auth0EventsDLQ:
    Type: AWS::SQS::Queue
    Properties:
      QueueName: Auth0EventsDLQ

  Auth0EventsQueue:
    Type: AWS::SQS::Queue
    Properties:
      QueueName: Auth0EventsQueue
      VisibilityTimeout: 1
      RedrivePolicy:
        deadLetterTargetArn: !GetAtt Auth0EventsDLQ.Arn
        maxReceiveCount: 10
```

## Debugging

* Query initialization scripts completed:

```sh
curl -s localhost:4566/_localstack/init/ready
```

* AWS client query examples (e.g. verify SQS queues created)

```sh
AWS_ACCESS_KEY_ID=test AWS_SECRET_ACCESS_KEY=test AWS_DEFAULT_REGION=us-east-1 \
  aws --endpoint-url=http://localhost:${LOCALSTACK_PORT:-4566} sqs list-queues
```
