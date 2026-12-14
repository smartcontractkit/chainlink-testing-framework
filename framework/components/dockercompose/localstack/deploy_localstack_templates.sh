#!/bin/bash

set -euo pipefail
shopt -s nullglob # skip deployment when there are no templates

for t in /etc/localstack/init/templates/*.y*ml; do
  echo "deploying $(basename "$t")"
  awslocal cloudformation deploy \
    --region "${AWS_DEFAULT_REGION:-us-east-1}" \
    --stack-name "$(basename "${t%.*}")" \
    --template-file "$t" \
    --no-fail-on-empty-changeset
done
