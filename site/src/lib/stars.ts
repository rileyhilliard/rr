import { fetchStarCount } from "@steamfield/ui/github-star";

const counts = new Map<string, Promise<number | null>>();

/** The repo's star count at build time, or null when GitHub can't be reached. */
export function starCount(repo: string): Promise<number | null> {
  let count = counts.get(repo);
  if (!count) {
    const token = process.env.GITHUB_TOKEN;
    count = fetchStarCount(repo, token ? { token } : {});
    counts.set(repo, count);
  }
  return count;
}
