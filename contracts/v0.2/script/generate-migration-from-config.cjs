const path = require("path");
const moment = require("moment");
const { parseArgs } = require("node:util");
const { writeFileSync, existsSync, mkdirSync } = require("node:fs");
const axios = require("axios");

const readArgs = async () => {
  const requiredArgs = ["--chain"];
  const options = { chain: { type: "string" } };
  const { values } = parseArgs({ requiredArgs, options });
  return values;
};

const fetchConfigData = async (chain) => {
  // Reads orakl-config via the GitHub API; needs GH_TOKEN (e.g. `GH_TOKEN=$(gh auth token)`).
  const token = process.env.GH_TOKEN;
  if (!token) {
    throw new Error("GH_TOKEN is not set (e.g. GH_TOKEN=$(gh auth token))");
  }
  const url = `https://api.github.com/repos/Bisonai/orakl-config/contents/${chain}_feeds.json?ref=master`;
  const headers = { Authorization: `Bearer ${token}`, Accept: "application/vnd.github.raw+json" };
  try {
    const { data } = await axios.get(url, { headers });
    // offchain configs are observed only, not deployed (orakl node: configfetch.Onchain)
    return data.filter((config) => !config.offchain).map((config) => config.name);
  } catch (error) {
    console.error(`Failed to fetch config data from ${url}:`, error);
    throw error;
  }
};

const createResultObject = (names) => ({
  deploy: {},
  deployFeed: {
    feedNames: names,
  },
});

const ensureDirectoryExistence = (dirPath) => {
  if (!existsSync(dirPath)) {
    mkdirSync(dirPath, { recursive: true });
  }
};

const writeToFile = (filePath, data) => {
  writeFileSync(filePath, JSON.stringify(data, null, 2));
};

async function main() {
  let { chain } = await readArgs();
  chain = chain || "test";

  const names = await fetchConfigData(chain);
  const result = createResultObject(names);

  const date = moment().format("YYYYMMDDHHMMSS");
  const fileName = `${date}_deploy.json`;

  const savePath = path.join(
    __filename,
    `../../migration/${chain}/SubmissionProxy`
  );
  ensureDirectoryExistence(savePath);

  const filePath = path.join(savePath, fileName);
  writeToFile(filePath, result);
  console.log(`Migration file saved to: ${filePath}`);
}

main().catch((error) => {
  console.error(error);
  process.exitCode = 1;
});
