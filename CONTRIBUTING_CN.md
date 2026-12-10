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

# 为 seata-go 做贡献

如果你有兴趣为 seata-go 贡献代码，我们会热烈欢迎。首先，我们非常鼓励这种意愿。这是为您提供的贡献指南列表。

[[English Contributing Document](./CONTRIBUTING.md)]

## 话题

* [报告一般问题](#报告一般问题)
* [代码和文档贡献](#代码和文档贡献)
* [测试用例贡献](#测试用例贡献)
* [参与帮助任何事情](#参与帮助任何事情)
* [代码风格](#代码风格)

## 报告一般问题

如果怀疑发现了安全漏洞，请通过[ASF 的漏洞报告渠道](https://www.apache.org/security/#reporting-a-vulnerability)私下联系安全团队。公开 issue 适用于普通缺陷。

老实说我们把每一个 seata-go 用户都视为非常善良的贡献者。在体验了 seata-go 之后，您可能会对项目有一些反馈。然后随时通过 [NEW ISSUE](https://github.com/apache/incubator-seata-go/issues/new/choose)打开一个问题。

因为我们在一个分布式的方式合作项目 seata-go，我们欣赏写得很好的，详细的，准确的问题报告。为了让沟通更高效，我们希望每个人都可以搜索您的问题是否在搜索列表中。如果您发现它存在，请在现有问题下的评论中添加您的详细信息，而不是打开一个全新的问题。

为了使问题细节尽可能标准，我们为问题报告者设置了一个[问题模板](./.github/ISSUE_TEMPLATE) 请务必按照说明填写模板中的字段。

有很多情况你可以打开一个问题：

* 错误报告
* 功能要求
* 性能问题
* 功能提案
* 功能设计
* 需要帮助
* 文档不完整
* 测试改进
* 关于项目的任何问题
* 等等

另外我们必须提醒的是，在填写新问题时，请记住从您的帖子中删除敏感数据。敏感数据可能是密码、密钥、网络位置、私人业务数据等。

## 代码和文档贡献

鼓励采取一切措施使 seata-go 项目变得更好。在 GitHub 上，seata-go 的每项改进都可以通过 PR（Pull Request 的缩写）实现。

* 如果您发现错别字，请尝试修复它！
* 如果您发现错误，请尝试修复它！
* 如果您发现一些多余的代码，请尝试删除它们！
* 如果您发现缺少一些测试用例，请尝试添加它们！
* 如果您可以增强功能，请**不要**犹豫！
* 如果您发现代码晦涩难懂，请尝试添加注释以使其更加易读！
* 如果您发现代码丑陋，请尝试重构它！
* 如果您能帮助改进文档，那就再好不过了！
* 如果您发现文档不正确，只需执行并修复它！
* ...

实际上不可能完整地列出它们。记住一个原则：

> 我们期待您的任何PR。

由于您已准备好通过 PR 改进 seata-go，我们建议您可以在此处查看 PR 规则。

* [工作区准备](#工作区准备)
* [分支定义](#分支定义)
* [提交规则](#提交规则)
* [PR说明](#PR说明)

### 工作区准备

在 GitHub 上 fork [apache/incubator-seata-go](https://github.com/apache/incubator-seata-go)。克隆自己的 fork，并将 Apache 仓库添加为上游。把下面的 YOUR-LOGIN 替换为你的 GitHub 用户名。

```sh
git clone https://github.com/YOUR-LOGIN/incubator-seata-go.git
cd incubator-seata-go
git remote add upstream https://github.com/apache/incubator-seata-go.git
git fetch upstream
git switch -c my-change upstream/master
```

### 分支定义

向 [apache/incubator-seata-go 的 master 分支](https://github.com/apache/incubator-seata-go/tree/master)提交针对本仓库的拉取请求。

### 提交规则

实际上，在 seata-go 中，我们在提交时会认真对待两条规则：

* [提交消息](#提交消息)
* [提交内容](#提交内容)

#### 提交消息

提交消息可以帮助审稿人更好地理解提交 PR 的目的是什么。它还可以帮助加快代码审查过程。我们鼓励贡献者使用显式的提交信息，而不是模糊的信息。一般来说，我们提倡以下提交消息类型：

* docs: xxxx. For example, "docs: add docs about seata-go cluster installation".
* feature: xxxx.For example, "feature: support oracle in AT mode".
* bugfix: xxxx. For example, "bugfix: fix panic when input nil parameter".
* optimize: xxxx. For example, "optimize: simplify to make codes more readable".
* test: xxx. For example, "test: add unit test case for func InsertIntoArray".
* 其他可读和显式的表达方式。

另一方面，我们不鼓励贡献者通过以下方式提交消息：

* ~~修复错误~~
* ~~更新~~
* ~~添加文档~~

如果你不知道该怎么做，请参阅 [如何编写 Git 提交消息](http://chris.beams.io/posts/git-commit/) 作为开始。

#### 提交内容

提交内容表示一次提交中包含的所有内容更改。我们最好在一次提交中包含可以支持审阅者完整审查的内容，而无需任何其他提交的帮助。换句话说，一次提交中的内容可以通过 CI 以避免代码混乱。简而言之，我们需要牢记三个小规则：

* 避免在提交中进行非常大的更改；
* 每次提交都完整且可审查。
* 提交时检查 git config(`user.name`, `user.email`) 以确保它与您的 GitHub ID 相关联。

```bash
git config --get user.name
git config --get user.email
```

* 在 PR 模板的 `release-note` 中填写分类、一行英文说明（`en`）和一行中文说明（`zh`）。无需发布说明时填写 `NONE`。修改 `changes/` 下文件的 PR 将被禁止合并。


另外，在代码变更部分，我们建议所有贡献者阅读 seata-go 的 [代码风格](#代码风格)。

无论是提交信息，还是提交内容，我们都更加重视代码审查。

#### 格式化代码

提交代码之前，在项目根目录下执行格式化代码的脚本：

~~~shell
sh goimports.sh
~~~


### PR说明

PR 是更改 seata-go 项目文件的唯一方法。为了帮助审查人更好地理解你的目的，PR 描述不能太详细。我们鼓励贡献者遵循 [PR 模板](./.github/PULL_REQUEST_TEMPLATE.md) 来完成拉取请求。

合并到 `master` 后，CI 会更新置顶的 **Unreleased changelog** Issue，并提供 `dev.md` 和 `dev_zh.md` 下载。自动记录从工作流启用后开始，收录最近一次非预发布的 GitHub Release 之后合入的 PR。原有手写日志保存在 [changes/](./changes/)。
如需更正条目，可以编辑对应已合并 PR 的发布说明，再在 `master` 上重新运行 **Unreleased changelog**。

## 测试用例贡献

任何测试用例都会受到欢迎。目前，seata-go 功能测试用例是高优先级的。

* 对于单元测试，在文件目录下创建一个 xxx_test.go 文件即可

## 参与帮助任何事情

我们选择 GitHub 作为 seata-go 协作的主要场所。所以 seata-go 的最新更新总是在这里。尽管通过 PR 贡献是一种明确的帮助方式，但我们仍然呼吁其他方式。

* 如果可以的话，回复别人的问题；
* 帮助解决其他用户的问题；
* 帮助审查他人的 PR 设计；
* 帮助审查其他人在 PR 中的代码；
* 讨论 seata-go以使事情更清楚；
* 在Github之外宣传 seata-go 技术；
* 写关于 seata-go 的博客等等。


## 代码风格

Seata-go 代码风格参考[uber-go/guide](https://github.com/uber-go/guide) 。


### IDE插件安装（非必须）

*没有必要安装，如果你想在编码的时候发现问题。*

安装 go fmt 和 goimports 插件，详情参考：https://github.com/golang/tools
