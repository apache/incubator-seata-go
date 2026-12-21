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

const { execFileSync } = require('node:child_process')
const fs = require('node:fs')
const path = require('node:path')

const workflow = '.github/workflows/unreleased-changelog.yml'
const title = 'Unreleased changelog'
const marker = '<!-- seata-go:unreleased-changelog -->'
const categories = {
  feature: ['Features', '新功能'],
  bugfix: ['Bug fixes', '问题修复'],
  optimize: ['Performance improvements', '性能优化'],
  test: ['Tests', '测试'],
  docs: ['Documentation', '文档'],
}

function parseNote(body, source = 'PR description') {
  const invalid = () => {
    throw new Error(`${source}: expected one fenced release-note block with type (feature, bugfix, optimize, test or docs), en and zh on separate lines, or NONE.`)
  }
  const parts = (body || '').replace(/\r\n/g, '\n').split(/^```release-note[ \t]*$/m)
  if (parts.length !== 2) invalid()
  const end = parts[1].search(/^```[ \t]*$/m)
  if (end === -1) invalid()
  const value = parts[1].slice(0, end).trim()
  if (value === 'NONE') return null

  const note = {}
  for (const line of value.split('\n')) {
    const match = /^(type|en|zh):[ \t]*(.+)$/.exec(line.trim())
    if (!match || !match[2].trim() || Object.hasOwn(note, match[1])) invalid()
    note[match[1]] = match[2].trim()
  }
  if (!Object.hasOwn(categories, note.type) || !note.en || !note.zh) invalid()
  return note
}

function unreleasedCommits(releaseTag) {
  const git = (...args) => execFileSync('git', args, {
    cwd: process.env.GITHUB_WORKSPACE, encoding: 'utf8',
  }).trim()
  // The old handwritten notes use a different format and remain accessible in changes/.
  const activation = git('log', '-1', '--first-parent', '--diff-filter=A', '--format=%H', '--', workflow)
  if (!activation) throw new Error(`Cannot find the commit that introduced ${workflow}.`)
  const range = ['HEAD', '^' + activation]
  if (releaseTag) range.push('^refs/tags/' + releaseTag)
  return git('rev-list', '--first-parent', ...range).split('\n').filter(Boolean)
}

async function mergedNotes(github, repo, commits) {
  const pending = new Set(commits)
  const notes = new Map()
  let cursor = null
  while (pending.size) {
    const { repository } = await github.graphql(`
      query($owner: String!, $repo: String!, $head: GitObjectID!, $cursor: String) {
        repository(owner: $owner, name: $repo) {
          object(oid: $head) { ... on Commit {
            history(first: 40, after: $cursor) {
              pageInfo { hasNextPage endCursor }
              nodes {
                oid
                associatedPullRequests(first: 10) { nodes {
                  number body merged baseRefName mergeCommit { oid }
                } }
              }
            }
          } }
        }
      }`, { ...repo, head: commits[0], cursor })
    const history = repository.object.history
    for (const commit of history.nodes) {
      if (!pending.delete(commit.oid)) continue
      const pr = commit.associatedPullRequests.nodes.find(p =>
        p.baseRefName === 'master' && p.mergeCommit?.oid === commit.oid)
      if (!pr) continue // A direct push has no release note.
      if (!pr.merged) throw new Error(`GitHub has not finished merging PR #${pr.number}. Rerun the workflow.`)
      const note = parseNote(pr.body, 'PR #' + pr.number)
      if (note) notes.set(commit.oid, { ...note, number: pr.number })
    }
    if (pending.size && !history.pageInfo.hasNextPage) {
      throw new Error('GitHub returned incomplete master history. Rerun the workflow.')
    }
    cursor = history.pageInfo.endCursor
  }
  return commits.filter(sha => notes.has(sha)).map(sha => notes.get(sha))
}

function plainText(value) {
  // The bot republishes contributor text. Keep mentions, HTML and Markdown formatting literal.
  return value.replace(/&/g, '&amp;').replace(/</g, '&lt;').replace(/>/g, '&gt;')
    .replace(/@/g, '&#64;').replace(/([\\\x60*_[\]~|])/g, '\\$1')
}

function render(notes, repoUrl, language) {
  const english = language === 'en'
  const lines = [english ? '# Unreleased changes' : '# 尚未发布的变更']
  for (const [type, headings] of Object.entries(categories)) {
    const entries = notes.filter(note => note.type === type)
    if (!entries.length) continue
    lines.push('', '## ' + headings[english ? 0 : 1], '')
    for (const note of entries) {
      lines.push(`- ${plainText(note[language])} ([#${note.number}](${repoUrl}/pull/${note.number}))`)
    }
  }
  if (!notes.length) lines.push('', english ? 'No entries yet.' : '暂无记录。')
  const previous = english ? ['Earlier development notes', 'dev.md'] : ['早期开发记录', 'dev_zh.md']
  lines.push('', `[${previous[0]}](${repoUrl}/blob/master/changes/${previous[1]})`, '')
  return lines.join('\n')
}

const outputDir = () => path.join(process.env.RUNNER_TEMP, 'changelog')

async function generate(github, context) {
  let releaseTag
  try {
    const { data } = await github.rest.repos.getLatestRelease(context.repo)
    releaseTag = data.tag_name
  } catch (error) {
    if (error.status !== 404) throw error // A new repository can have no releases.
  }
  const notes = await mergedNotes(github, context.repo, unreleasedCommits(releaseTag))
  const url = `${context.serverUrl}/${context.repo.owner}/${context.repo.repo}`
  fs.mkdirSync(outputDir(), { recursive: true })
  fs.writeFileSync(path.join(outputDir(), 'dev.md'), render(notes, url, 'en'))
  fs.writeFileSync(path.join(outputDir(), 'dev_zh.md'), render(notes, url, 'zh'))
}

function issueBody(english, chinese, artifactUrl) {
  const footer = `[Download both Markdown files / 下载中英文 Markdown](${artifactUrl})`
  const body = [marker, english, chinese, footer].join('\n\n')
  if (Buffer.byteLength(body) <= 65536) return body
  // Leave space for both languages and the download link inside GitHub's issue-body limit.
  const excerpt = text => {
    if (Buffer.byteLength(text) <= 30000) return text
    const prefix = Buffer.from(text).subarray(0, 30000).toString()
    return prefix.slice(0, prefix.lastIndexOf('\n')) + '\n\n…'
  }
  return [marker, excerpt(english), excerpt(chinese), footer].join('\n\n')
}

async function publish(github, repo) {
  const read = name => fs.readFileSync(path.join(outputDir(), name), 'utf8').trimEnd()
  const body = issueBody(read('dev.md'), read('dev_zh.md'), process.env.ARTIFACT_URL)
  const issues = github.rest.issues
  let target
  for await (const { data } of github.paginate.iterator(issues.listForRepo, {
    ...repo, creator: 'github-actions[bot]', state: 'all', per_page: 100,
  })) {
    target = data.find(i => !i.pull_request && i.user?.login === 'github-actions[bot]' && i.body?.startsWith(marker))
    if (target) break
  }
  if (!target) {
    target = (await issues.create({ ...repo, title, body })).data
  } else if (target.body !== body || target.state !== 'open' || target.title !== title) {
    await issues.update({ ...repo, issue_number: target.number, title, body, state: 'open' })
  }

  const { node } = await github.graphql(
    'query($id: ID!) { node(id: $id) { ... on Issue { isPinned } } }', { id: target.node_id })
  if (!node.isPinned) {
    try {
      await github.graphql('mutation($id: ID!) { pinIssue(input: {issueId: $id}) { issue { number } } }',
        { id: target.node_id })
    } catch (error) {
      throw new Error('Updated ' + target.html_url + ' but could not pin it: ' + error.message)
    }
  }
  return target.html_url
}

module.exports = { parseNote, generate, publish, render, issueBody }
