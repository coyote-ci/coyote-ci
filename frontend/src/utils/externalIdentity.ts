export const githubIssuer = "urn:coyote:identity:github.com";
export const maxGitHubUserID = "9223372036854775807";

export function validGitHubUserID(subject: string) {
  return (
    /^[1-9][0-9]*$/.test(subject) &&
    (subject.length < maxGitHubUserID.length ||
      (subject.length === maxGitHubUserID.length && subject <= maxGitHubUserID))
  );
}
