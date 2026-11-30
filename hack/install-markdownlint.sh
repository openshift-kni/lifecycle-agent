#!/bin/bash -xe
# Following example of: https://github.com/openshift/enhancements/blob/master/hack/install-markdownlint.sh

cat /etc/redhat-release || echo "No /etc/redhat-release"

# markdownlint 0.42 and markdownlint-cli2 0.24 both declare "engines": {"node": ">=22"}.
# RHEL/UBI 9 and Fedora both provide a nodejs:22 AppStream module, which is
# preferred over the nodesource repository the old node-14 instructions pointed
# at (those rpms are built for EL8 and cannot be installed on this UBI9 image).
dnf -y module enable nodejs:22
dnf -y install nodejs npm

node --version
npm --version

npm install -g markdownlint@0.42.2 markdownlint-cli2@0.24.2
