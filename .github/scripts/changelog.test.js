/*
 * Licensed to the Apache Software Foundation (ASF) under one or more
 * contributor license agreements.  See the NOTICE file distributed with
 * this work for additional information regarding copyright ownership.
 * The ASF licenses this file to You under the Apache License, Version 2.0
 * (the "License"); you may not use this file except in compliance with
 * the License.  You may obtain a copy of the License at
 *
 *     http://www.apache.org/licenses/LICENSE-2.0
 *
 * Unless required by applicable law or agreed to in writing, software
 * distributed under the License is distributed on an "AS IS" BASIS,
 * WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 * See the License for the specific language governing permissions and
 * limitations under the License.
 */

const assert = require('node:assert/strict')
const { execFileSync } = require('node:child_process')
const fs = require('node:fs')
const os = require('node:os')
const path = require('node:path')
const test = require('node:test')
const { parseNote, generate, publish, issueBody } = require('./changelog')

const repo = { owner: 'apache', repo: 'incubator-seata-go' }
const context = { repo, serverUrl: 'https://github.com' }
const block = text => '```release-note\n' + text + '\n```'
const body = (en, zh) => block(`type: bugfix\nen: ${en}\nzh: ${zh}`)

test('PR template accepts bilingual notes and NONE and rejects ambiguous or incomplete notes', () => {
  const template = fs.readFileSync(path.join(__dirname, '../PULL_REQUEST_TEMPLATE.md'), 'utf8')
  assert.throws(() => parseNote(template), /release-note/)
  const filled = template.replace('type:\nen:\nzh:', 'type: bugfix\nen: Handle nil\nzh: 处理空值')
  assert.deepEqual(parseNote(filled.replace(/\n/g, '\r\n')), { type: 'bugfix', en: 'Handle nil', zh: '处理空值' })
  assert.equal(parseNote(block('NONE')), null)
  for (const invalid of [null, block(''), block('type: other\nen: Fix\nzh: 修复'),
    block('type: docs\nen: Fix'), block('type: docs\nen: Fix\nzh:  '),
    block('type: docs\nen: First\nen: Second\nzh: 修复'), block('NONE') + '\n' + block('NONE'),
    block('NONE') + '\n```release-note\nNONE', '```release-note\nNONE']) {
    assert.throws(() => parseNote(invalid), /release-note/)
  }
})

function workspace(t) {
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), 'seata-changelog-'))
  const env = { GITHUB_WORKSPACE: dir, RUNNER_TEMP: dir, ARTIFACT_URL: 'https://example.org/artifacts/1' }
  for (const [key, value] of Object.entries(env)) {
    const previous = process.env[key]
    process.env[key] = value
    t.after(() => {
      if (previous === undefined) delete process.env[key]
      else process.env[key] = previous
    })
  }
  t.after(() => fs.rmSync(dir, { recursive: true, force: true }))
  return dir
}

test('rebuilds both files from master across pages, retries and release boundaries', async t => {
  const dir = workspace(t)
  const git = (...args) => execFileSync('git', ['-c', 'commit.gpgsign=false', '-c', 'core.hooksPath=/dev/null', ...args],
    { cwd: dir, encoding: 'utf8' }).trim()
  git('init', '-q', '-b', 'master')
  git('config', 'user.name', 'CI')
  git('config', 'user.email', 'ci@example.org')
  const commit = subject => {
    git('commit', '-qm', subject, '--allow-empty')
    return git('rev-parse', 'HEAD')
  }
  fs.mkdirSync(path.join(dir, '.github/workflows'), { recursive: true })
  fs.writeFileSync(path.join(dir, '.github/workflows/unreleased-changelog.yml'), '')
  git('add', '.github')
  const activation = commit('Enable the workflow')
  const released = commit('Already released')
  git('tag', 'v1.0.0')
  const first = commit('First fix')
  git('tag', 'v1.1.0-rc01')
  const second = commit('Second fix')
  const noNote = commit('Internal change')
  const direct = commit('Direct push')
  const node = (oid, number, note) => ({
    oid, associatedPullRequests: { nodes: number ? [{
      baseRefName: 'master', merged: true, mergeCommit: { oid }, number, body: note,
    }] : [] },
  })
  const pages = [
    [node(direct), node(noNote, 30, block('NONE')), node(second, 12, body('Two fixes', '两项修复'))],
    [node(first, 20, body('Handle @user <nil>', '处理空值')), node(released, 1, body('Older', '更早')), node(activation)],
  ]
  let tag = 'v1.0.0'
  const github = {
    rest: { repos: { getLatestRelease: async () => {
      if (!tag) throw Object.assign(new Error('No releases'), { status: 404 })
      return { data: { tag_name: tag } }
    } } },
    graphql: async (_query, { head, cursor }) => {
      assert.equal(head, direct)
      const i = cursor ? 1 : 0
      return { repository: { object: { history: {
        nodes: pages[i], pageInfo: { hasNextPage: !i, endCursor: i ? null : 'older' },
      } } } }
    },
  }
  const read = name => fs.readFileSync(path.join(dir, 'changelog', name), 'utf8')
  await generate(github, context)
  const en = read('dev.md')
  const zh = read('dev_zh.md')
  for (const file of [en, zh]) {
    assert.deepEqual([...file.matchAll(/\/pull\/(\d+)\)/g)].map(m => m[1]), ['12', '20'])
  }
  assert.match(en, /Handle &#64;user &lt;nil&gt;/)
  assert.match(zh, /两项修复/)
  await generate(github, context)
  assert.equal(read('dev.md'), en)
  pages[1][0].associatedPullRequests.nodes[0].body = block('missing translation')
  await assert.rejects(generate(github, context), /PR #20/)
  assert.equal(read('dev_zh.md'), zh)
  pages[1][0] = node(first, 20, body('Fixed', '已修复'))
  tag = null
  await generate(github, context)
  assert.match(read('dev.md'), /Older/)
  git('tag', 'v1.1.0')
  tag = 'v1.1.0'
  await generate(github, context)
  assert.match(read('dev_zh.md'), /暂无记录/)
})

test('publishes one bot-owned issue, including when the first pin fails', async t => {
  const dir = path.join(workspace(t), 'changelog')
  fs.mkdirSync(dir)
  fs.writeFileSync(path.join(dir, 'dev.md'), '# Unreleased changes\n')
  fs.writeFileSync(path.join(dir, 'dev_zh.md'), '# 尚未发布的变更\n')
  const issues = []
  let pinned = false
  let canPin = false
  let updates = 0
  const github = {
    paginate: { iterator: async function* () { yield { data: issues } } },
    rest: { issues: {
      listForRepo() {},
      create: async ({ title, body }) => {
        const data = { title, body, state: 'open', number: 42, node_id: 'I_42',
          user: { login: 'github-actions[bot]' }, html_url: 'https://example.org/issues/42' }
        issues.push(data)
        return { data }
      },
      update: async ({ issue_number, body }) => {
        assert.equal(issue_number, 42)
        updates++
        issues.find(i => i.number === 42).body = body
      },
    } },
    graphql: async (query, { id }) => {
      assert.equal(id, 'I_42')
      if (query.includes('mutation')) {
        if (!canPin) throw new Error('No free pin slot')
        pinned = true
      }
      return { node: { isPinned: pinned } }
    },
  }
  const lookalike = { title: 'Unreleased changelog', body: '<!-- seata-go:unreleased-changelog -->',
    number: 7, user: { login: 'contributor' } }
  issues.push(lookalike)
  await assert.rejects(publish(github, repo), /pin slot/)
  canPin = true
  assert.equal(await publish(github, repo), 'https://example.org/issues/42')
  assert.ok(pinned)
  assert.equal(updates, 0)
  fs.appendFileSync(path.join(dir, 'dev_zh.md'), '修复测试\n')
  await publish(github, repo)
  assert.equal(issues.length, 2)
  assert.equal(updates, 1)
  assert.match(issues[1].body, /修复测试/)
  assert.equal(lookalike.body, '<!-- seata-go:unreleased-changelog -->')
})

test('large issues keep both languages, whole lines and a download link', () => {
  const url = 'https://example.org/download'
  const text = issueBody('# English\n' + 'an item\n'.repeat(10000), '# 中文\n' + '条目\n'.repeat(12000), url)
  assert.ok(Buffer.byteLength(text) <= 65536)
  assert.match(text, /# English/)
  assert.match(text, /# 中文/)
  assert.ok(text.includes(url))
  assert.ok(!text.includes('\ufffd'))
})
