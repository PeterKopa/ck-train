Feature: Play rbac-service-account

  @paired-playability
  Scenario Outline: Grant Deployment read access through <channel>
    Given I started challenge "rbac-service-account" through "<channel>"
    And only these checks pass after Start:
      | check ID              |
      | serviceaccount-exists |
    When I run these kubectl commands:
      | command |
      | kubectl create role deployment-reader --verb=get,list,watch --resource=deployments.apps -n {{namespace}} |
      | kubectl create rolebinding deployment-reader-binding --role=deployment-reader --serviceaccount={{namespace}}:ci-runner -n {{namespace}} |
    Then verification eventually passes all challenge checks

    Examples:
      | channel |
      | CLI     |
      | GUI     |
