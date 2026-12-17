# Contributing to replication-manager

Thank you for your interest in replication-manager. This page explains the
legal terms that apply to contributions, and the process for submitting one.

## Contributor License Agreement

replication-manager is published under the GNU General Public License,
version 3. SIGNAL18 CLOUD SAS also distributes it under commercial terms, for
example Cloud18 subscriptions and signed plugins. For this reason, every
external contribution is covered by a Contributor License Agreement (CLA)
governed by French law.

| Agreement | Who accepts it |
|---|---|
| [Individual CLA](CLA.md) | Every contributor |
| [Corporate CLA](CLA-CORPORATE.md) | Your employer, if the code you write belongs to them. Under French law (CPI L113-9) and most other jurisdictions, this is usually the case for code written as part of your job. |

What the CLA means for you, in short:

- **You keep your copyright.** You give Signal18 a non-exclusive licence. You do
  not transfer ownership.
- **Your contribution is published under the GPL v3.** It stays available under
  that licence in the public repository.
- **Signal18 may also license it under other terms,** including commercial
  terms.
- **Your authorship is kept** in the git history and in any author notices you
  add.

To accept the individual CLA, post the comment that the CLA bot asks for on
your first pull request. The pull request cannot be merged until every commit
author has signed. The bot records your GitHub account, the date and the CLA
version. You only need to sign once per CLA version. Contributions are governed
by the CLA version you accepted at the time you submitted them.

If your employer needs to sign the corporate CLA, send the signed document to
<contact@signal18.io> before you open your pull request.

Signal18 employees contributing as part of their job are not required to sign
the CLA.

## Process

1. Open a GitHub issue, or find an existing one, that describes the problem or
   the feature. Issues labelled `help wanted` are open to outside contributors.
2. Create a branch from `develop` and open a pull request against `develop`.
3. Fill in the pull request template, including the issue link and the CLA box.

The engineering rules for changes are in
[doc/implementation/DEVELOPMENT_LAWS.md](doc/implementation/DEVELOPMENT_LAWS.md).

## Work reserved for maintainers

Removing dead code, dropping dependencies and similar cleanup are maintenance
tasks that maintainers do themselves. Please do not open pull requests for
them, or for any issue labelled `maintainer-only`. Such pull requests are
closed without review.
