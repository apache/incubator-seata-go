<!--
    Licensed to the Apache Software Foundation (ASF) under one or more
    contributor license agreements.  See the NOTICE file distributed with
    this work for additional information regarding copyright ownership.
    The ASF licenses this file to You under the Apache License, Version 2.0
    (the "License"); you may not use this file except in compliance with
    the License.  You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0
    
    Unless required by applicable law or agreed to in writing, software
    distributed under the License is distributed on an "AS IS" BASIS,
    WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
    See the License for the specific language governing permissions and
    limitations under the License.
-->
# Contributing to seata-go

It is warmly welcomed if you have interest to hack on seata-go. First, we encourage this kind of willing very much. And here is a list of contributing guide for you.

[[中文贡献文档](./CONTRIBUTING_CN.md)]

## Topics

* [Reporting general issues](#reporting-general-issues)
* [Code and doc contribution](#code-and-doc-contribution)
* [Test case contribution](#test-case-contribution)
* [Engage to help anything](#engage-to-help-anything)
* [Code Style](#code-style)

## Reporting general issues

For a suspected security vulnerability, contact the security team privately through the [ASF vulnerability reporting process](https://www.apache.org/security/#reporting-a-vulnerability). Use the public issue tracker for ordinary bugs.

To be honest, we regard every user of seata-go as a very kind contributor. After experiencing seata-go, you may have some feedback for the project. Then feel free to open an issue via [NEW ISSUE](https://github.com/apache/incubator-seata-go/issues/new/choose).

Since we collaborate project seata-go in a distributed way, we appreciate **WELL-WRITTEN**, **DETAILED**, **EXPLICIT** issue reports. To make the communication more efficient, we wish everyone could search if your issue is an existing one in the searching list. If you find it existing, please add your details in comments under the existing issue instead of opening a brand new one.

To make the issue details as standard as possible, we setup an [ISSUE TEMPLATE](./.github/ISSUE_TEMPLATE) for issue reporters. Please **BE SURE** to follow the instructions to fill fields in template.

There are a lot of cases when you could open an issue:

* bug report
* feature request
* performance issues
* feature proposal
* feature design
* help wanted
* doc incomplete
* test improvement
* any questions on project
* and so on

Also we must remind that when filling a new issue, please remember to remove the sensitive data from your post. Sensitive data could be password, secret key, network locations, private business data and so on.

## Code and doc contribution

Every action to make project seata-go better is encouraged. On GitHub, every improvement for seata-go could be via a PR (short for pull request).

* If you find a typo, try to fix it!
* If you find a bug, try to fix it!
* If you find some redundant codes, try to remove them!
* If you find some test cases missing, try to add them!
* If you could enhance a feature, please **DO NOT** hesitate!
* If you find code implicit, try to add comments to make it clear!
* If you find code ugly, try to refactor that!
* If you can help to improve documents, it could not be better!
* If you find document incorrect, just do it and fix that!
* ...

Actually it is impossible to list them completely. Just remember one principle:

> WE ARE LOOKING FORWARD TO ANY PR FROM YOU.

Since you are ready to improve seata-go with a PR, we suggest you could take a look at the PR rules here.

* [Workspace Preparation](#workspace-preparation)
* [Branch Definition](#branch-definition)
* [Commit Rules](#commit-rules)
* [PR Description](#pr-description)

### Workspace Preparation

Fork [apache/incubator-seata-go](https://github.com/apache/incubator-seata-go) on GitHub. Clone your fork and add the Apache repository as its upstream. Replace YOUR-LOGIN with your GitHub username.

```sh
git clone https://github.com/YOUR-LOGIN/incubator-seata-go.git
cd incubator-seata-go
git remote add upstream https://github.com/apache/incubator-seata-go.git
git fetch upstream
git switch -c my-change upstream/master
```

### Branch Definition

Open your pull request against [the master branch of apache/incubator-seata-go](https://github.com/apache/incubator-seata-go/tree/master).

### Commit Rules

Actually in seata-go, we take two rules serious when committing:

* [Commit Message](#commit-message)
* [Commit Content](#commit-content)

#### Commit Message

Commit message could help reviewers better understand what is the purpose of submitted PR. It could help accelerate the code review procedure as well. We encourage contributors to use **EXPLICIT** commit message rather than ambiguous message. In general, we advocate the following commit message type:

* docs: xxxx. For example, "docs: add docs about seata-go cluster installation".
* feature: xxxx.For example, "feature: support oracle in AT mode".
* bugfix: xxxx. For example, "bugfix: fix panic when input nil parameter".
* optimize: xxxx. For example, "optimize: simplify to make codes more readable".
* test: xxx. For example, "test: add unit test case for func InsertIntoArray".
* other readable and explicit expression ways.

On the other side, we discourage contributors from committing message like the following ways:

* ~~fix bug~~
* ~~update~~
* ~~add doc~~

If you get lost, please see [How to Write a Git Commit Message](http://chris.beams.io/posts/git-commit/) for a start.

#### Commit Content

Commit content represents all content changes included in one commit. We had better include things in one single commit which could support reviewer's complete review without any other commits' help. In another word, contents in one single commit can pass the CI to avoid code mess. In brief, there are three minor rules for us to keep in mind:

* avoid very large change in a commit;
* complete and reviewable for each commit.
* check git config(`user.name`, `user.email`) when committing to ensure that it is associated with your GitHub ID.

```bash
git config --get user.name
git config --get user.email
```

* Fill in the PR template's `release-note` block with a type and one line each in English (`en`) and Chinese (`zh`), or enter `NONE` for changes without a release note. PRs that modify `changes/` cannot merge.


In addition, in the code change part, we suggest that all contributors should read the [code style of seata-go](#code-style).

No matter commit message, or commit content, we do take more emphasis on code review.


#### Format your code

Before submitting the code, execute the script of formatting the code under the project root directory:

~~~shell
sh goimports.sh
~~~

### PR Description

PR is the only way to make change to seata-go project files. To help reviewers better get your purpose, PR description could not be too detailed. We encourage contributors to follow the [PR template](./.github/PULL_REQUEST_TEMPLATE.md) to finish the pull request.

After a merge to `master`, CI updates the pinned **Unreleased changelog** issue and uploads `dev.md` and `dev_zh.md` together. Notes start when the workflow is enabled and cover PRs since the latest published non-prerelease GitHub release. Earlier handwritten notes remain in [changes/](./changes/).
To correct an entry, edit its merged PR's release note and rerun **Unreleased changelog** on `master`.

## Test case contribution

Any test case will be welcomed. Currently, seata-go functional test cases are of high priority.

- For unit tests, create a XXX_test.go file in the file directory of go file

## Engage to help anything

We choose GitHub as the primary place for seata-go to collaborate. So the latest updates of seata-go are always here. Although contributions via PR is an explicit way to help, we still call for any other ways.

* reply to other's issues if you could;
* help solve other user's problems;
* help review other's PR design;
* help review other's codes in PR;
* discuss about seata-go to make things clearer;
* advocate seata-go technology beyond GitHub;
* write blogs on seata-go and so on.


## Code Style

Seata-go code style reference [uber-go/guide](https://github.com/uber-go/guide) 。


### IDE Plugin Install（not necessary）

*It is not necessary to install, if you want to find a problem when you are coding.*

install go fmt 和 goimports plugin，detailed reference：https://github.com/golang/tools


In a word, **ANY HELP IS CONTRIBUTION.**
