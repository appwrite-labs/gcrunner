#!/bin/bash -e
# CI jobs ask setup-php for this PHP; with it installed setup-php switches to it
# instead of downloading it, and the PPA is already configured for extensions.
set -o pipefail
version=$(jq -r '.php.version' "${APPWRITE_TOOLSET}")
ppa=$(jq -r '.php.ppa' "${APPWRITE_TOOLSET}")

apt-get install -y --no-install-recommends software-properties-common
add-apt-repository -y "ppa:${ppa}"
apt-get update

packages=()
for extension in $(jq -r '.php.extensions[]' "${APPWRITE_TOOLSET}"); do
    packages+=("php${version}-${extension}")
done
apt-get install -y --no-install-recommends "php${version}-cli" "php${version}-dev" "${packages[@]}"

update-alternatives --set php "/usr/bin/php${version}"
php --version | head -n 1
